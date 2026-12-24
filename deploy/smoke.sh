#!/bin/sh
# 버려도 되는 systemd Linux에서 유닛과 이미지를 실제로 실행해 확인한다.
#
#   make image && sudo deploy/smoke.sh
#
# 사용자, 서비스, /etc/pulse, /var/lib/pulse, 컨테이너를 만들고 끝나면 지운다.
# Pulse의 흔적이 이미 있으면 아무것도 바꾸지 않고 끝낸다.
set -eu
cd "$(dirname "$0")/.."

base=http://127.0.0.1:8080
units='pulse-server.service pulse-agent.service'
container=pulse-smoke
target=pulse-smoke-target
volume=pulse-smoke-data

say() { echo "== $*"; }
fail() {
	echo "실패: $*" >&2
	exit 1
}

# --- 바꾸기 전에 확인한다. 여기서 끝나면 아무것도 지우지 않는다.
[ "$(uname -s)" = Linux ] || fail "Linux에서만 실행한다"
[ "$(id -u)" = 0 ] || fail "root로 실행한다"
[ -d /run/systemd/system ] || fail "systemd가 실행 중이 아니다"
for tool in curl jq ss docker openssl systemd-analyze; do
	command -v "$tool" >/dev/null || fail "$tool 이 필요하다"
done
for path in /etc/pulse /var/lib/pulse /usr/local/bin/pulse-server /usr/local/bin/pulse-agent \
	/etc/systemd/system/pulse-server.service /etc/systemd/system/pulse-agent.service \
	/etc/systemd/system/pulse-server.service.d; do
	if [ -e "$path" ] || [ -L "$path" ]; then fail "$path 가 이미 있다. 실제 서버에서는 실행하지 않는다"; fi
done
if id pulse >/dev/null 2>&1 || getent group pulse >/dev/null; then fail "pulse 사용자나 그룹이 이미 있다"; fi
[ -z "$(ss -ltnH '( sport = :8080 or sport = :8081 )')" ] || fail "8080이나 8081 포트를 다른 프로그램이 쓰고 있다"
docker info >/dev/null 2>&1 || fail "Docker에 연결할 수 없다"
for name in "$container" "$target"; do
	if docker container inspect "$name" >/dev/null 2>&1; then fail "컨테이너 $name 이 이미 있다"; fi
done
if docker volume inspect "$volume" >/dev/null 2>&1; then fail "볼륨 $volume 이 이미 있다"; fi

case $(uname -m) in
x86_64) arch=amd64 ;;
aarch64) arch=arm64 ;;
*) fail "지원하지 않는 구조다" ;;
esac
server=dist/pulse-server-linux-$arch
agent=dist/pulse-agent-linux-$arch
if [ ! -x "$server" ] || [ ! -x "$agent" ]; then fail "먼저 make image 를 실행한다"; fi
image=pulse-server:$("$server" -version | cut -d ' ' -f 2 | tr + -)
docker image inspect "$image" >/dev/null 2>&1 || fail "이미지 $image 가 없다. 먼저 make image 를 실행한다"

# --- 여기부터 만든 것은 끝날 때 모두 지운다.
cleanup() {
	code=$?
	trap - EXIT HUP INT TERM
	set +e
	if [ "$code" != 0 ]; then
		for unit in $units; do
			systemctl status --no-pager "$unit" | head -n 15
			journalctl --no-pager -n 40 -u "$unit"
		done
		docker logs --tail 40 "$container" 2>&1
		curl -s -m 5 "$base/api/v1/status"
		curl -s -m 5 "$base/api/v1/series"
	fi
	docker rm -fv "$container" "$target" >/dev/null 2>&1
	docker volume rm "$volume" >/dev/null 2>&1
	# shellcheck disable=SC2086 # 이름 두 개로 나눈다
	systemctl disable --now $units >/dev/null 2>&1
	rm -rf /etc/systemd/system/pulse-server.service /etc/systemd/system/pulse-agent.service \
		/etc/systemd/system/pulse-server.service.d /etc/pulse /var/lib/pulse \
		/usr/local/bin/pulse-server /usr/local/bin/pulse-agent
	systemctl daemon-reload
	# shellcheck disable=SC2086
	systemctl reset-failed $units >/dev/null 2>&1
	userdel pulse >/dev/null 2>&1
	exit "$code"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# within 초 명령: 명령이 성공할 때까지 1초마다 다시 해 본다.
within() {
	limit=$(($(date +%s) + $1))
	shift
	until "$@" >/dev/null 2>&1; do
		[ "$(date +%s)" -lt "$limit" ] || return 1
		sleep 1
	done
}
get() { curl -fsS -m 5 "$base$1"; }
# matches 경로 조건: 응답이 jq 조건에 맞는지 본다. 응답을 먼저 받아 두는 것은
# 파이프라인이 curl의 실패를 숨기고, jq 1.6은 빈 입력도 통과시키기 때문이다.
matches() {
	body=$(get "$1") || return 1
	[ -n "$body" ] || return 1
	printf '%s' "$body" | jq -e "$2" >/dev/null
}
healthy() { matches /healthz '.status == "ok"'; }
hosts_up() { matches /api/v1/hosts '(.hosts | length) == 2 and all(.hosts[]; .state == "up")'; }
collectors_up() { matches "/api/v1/status?host=$1" '(.collectors | length) > 0 and all(.collectors[]; .state == "up")'; }
stored() { matches /api/v1/status '.storage.state == "up"'; }
has_network() { matches "/api/v1/series?host=$1" 'any(.series[]; .metric == "net.rx_bytes_per_second")'; }
docker_up() { matches /api/v1/status 'any(.collectors[]; .name == "docker" and .state == "up")'; }
# query 호스트 지표 라벨 [from to]: 비어 있지 않은 점. 기간이 없으면 최근 1시간
query() {
	body=$(curl -fsS -m 5 -G "$base/api/v1/query" --data-urlencode "host=$1" --data-urlencode "metric=$2" --data-urlencode "label=$3" \
		${4:+--data-urlencode "from=$4" --data-urlencode "to=$5"}) || return 1
	[ -n "$body" ] || return 1
	printf '%s' "$body" | jq -ce '[.t, .avg] | transpose | map(select(.[1] != null)) | select(length > 0)'
}
has_value() { query "$@"; }
property() { systemctl show -p "$2" --value "$1"; }
restarted() { [ "$(property pulse-server MainPID)" != "$1" ] && healthy; }

# same_as_df 호스트 라벨: 사용률이 df의 / 와 2 %p 이내인지 본다.
same_as_df() {
	got=$(query "$1" disk.used_percent "$2" | jq '.[-1][1]')
	[ -n "$got" ] || fail "$1 $2: 사용률이 없다"
	want=$(df --output=pcent / | tail -n 1 | tr -d ' %')
	echo "$1 $2: Pulse $got %, df $want %"
	jq -en --argjson a "$got" --argjson b "$want" '($a - $b) | fabs <= 2' >/dev/null || fail "디스크 사용률이 df와 다르다"
}

say "유닛 설치"
useradd --system --no-create-home --shell /usr/sbin/nologin pulse
install -m 755 "$server" /usr/local/bin/pulse-server
install -m 755 "$agent" /usr/local/bin/pulse-agent
install -d -m 755 /etc/pulse
install -m 644 /dev/null /etc/pulse/pulse.yaml
install -m 600 /dev/null /etc/pulse/server.env
install -m 600 /dev/null /etc/pulse/agent.env
cat >/etc/pulse/pulse.yaml <<'YAML'
collector: {interval: 5s, host: main}
ingest: {listen: 127.0.0.1:8081, hosts: [agent]}
YAML
token=$(openssl rand -hex 32)
echo "PULSE_AGENT_TOKEN=$token" >/etc/pulse/server.env
cat >/etc/pulse/agent.env <<ENV
PULSE_SERVER_URL=http://127.0.0.1:8081
PULSE_AGENT_TOKEN=$token
PULSE_HOST_NAME=agent
PULSE_COLLECT_INTERVAL=5s
ENV
install -m 644 deploy/pulse-server.service deploy/pulse-agent.service /etc/systemd/system/
verified=$(systemd-analyze verify --recursive-errors=no /etc/systemd/system/pulse-server.service /etc/systemd/system/pulse-agent.service 2>&1) ||
	fail "systemd-analyze verify: $verified"
if echo "$verified" | grep -i pulse; then fail "유닛에 경고가 있다"; fi
systemctl daemon-reload
# shellcheck disable=SC2086
systemctl enable --now $units

say "유닛: 수집과 저장"
within 40 hosts_up || fail "두 호스트가 up이 되지 않는다"
for host in main agent; do
	within 20 collectors_up "$host" || fail "$host: up이 아닌 수집 항목이 있다"
	within 20 has_value "$host" disk.used_percent / || fail "$host: / 의 사용률이 없다"
	within 20 has_network "$host" || fail "$host: 네트워크 지표가 없다"
	same_as_df "$host" /
done
[ "$(stat -c '%a %U' /var/lib/pulse/pulse.db)" = "600 pulse" ] || fail "DB의 권한이 다르다"
[ "$(stat -c '%a %U' /var/lib/pulse)" = "700 pulse" ] || fail "데이터 폴더의 권한이 다르다"
for unit in $units; do
	[ "$(stat -c %U "/proc/$(property "$unit" MainPID)")" = pulse ] || fail "$unit: pulse 사용자로 실행되지 않는다"
	echo "$unit: 메모리 $(property "$unit" MemoryCurrent) 바이트"
done
[ "$(property pulse-server MemoryMax)" = 536870912 ] || fail "서버의 메모리 상한이 다르다"
[ "$(property pulse-agent MemoryMax)" = 100663296 ] || fail "에이전트의 메모리 상한이 다르다"

say "유닛: 재시작"
# 재시작 뒤에 새로 수집한 점이나 아직 저장 중인 점이 섞이지 않게 기간을 고정한다
sleep 20
from=$(date -u -d '1 hour ago' +%FT%TZ)
to=$(date -u -d '10 seconds ago' +%FT%TZ)
before=$(query main mem.used_percent "" "$from" "$to") || fail "재시작 전의 점이 없다"
pid=$(property pulse-server MainPID)
[ "$pid" -gt 0 ] || fail "서버가 실행 중이 아니다"
kill -9 "$pid"
within 30 restarted "$pid" || fail "강제로 끝낸 뒤 살아나지 않는다"
after=$(query main mem.used_percent "" "$from" "$to") || fail "재시작 뒤 이전 점이 없다"
[ "$before" = "$after" ] || fail "재시작 뒤 이전 점이 달라졌다: $before -> $after"
cp /etc/pulse/pulse.yaml /etc/pulse/good.yaml
echo 'log: {level: wrong}' >/etc/pulse/pulse.yaml
systemctl restart pulse-server || true # 시작하자마자 끝나면 실패로 알려줄 수 있다. 판정은 아래에서 한다
sleep 25
[ "$(property pulse-server NRestarts)" -ge 2 ] || fail "설정이 틀렸을 때 다시 시작하지 않는다"
if healthy >/dev/null 2>&1; then fail "틀린 설정으로 실행됐다"; fi
cat /etc/pulse/good.yaml >/etc/pulse/pulse.yaml
within 20 healthy || fail "설정을 고친 뒤 살아나지 않는다"
began=$(date +%s)
systemctl stop pulse-server pulse-agent
[ $(($(date +%s) - began)) -le 5 ] || fail "멈추는 데 5초가 넘게 걸린다"
for unit in $units; do
	[ "$(property "$unit" Result) $(property "$unit" ExecMainStatus)" = "success 0" ] || fail "$unit: 종료 코드가 0이 아니다"
done

say "이미지"
docker run -d --name "$container" --network host --stop-timeout 90 \
	--read-only --cap-drop ALL --security-opt no-new-privileges --memory 512m \
	--log-opt max-size=10m --log-opt max-file=3 \
	-v "$volume:/var/lib/pulse" -v /:/host:ro,rslave \
	-v /etc/pulse/pulse.yaml:/etc/pulse/pulse.yaml:ro -e PULSE_CONFIG=/etc/pulse/pulse.yaml \
	--env-file /etc/pulse/server.env -e PULSE_HOST_NAME=main "$image" >/dev/null
within 40 collectors_up main || fail "이미지: up이 아닌 수집 항목이 있다"
within 20 stored || fail "이미지: 볼륨에 저장하지 못한다"
within 20 has_value main disk.used_percent /host || fail "이미지: /host 의 사용률이 없다"
within 20 has_network main || fail "이미지: 네트워크 지표가 없다"
same_as_df main /host
[ "$(awk '$1 == "Uid:" { print $2 }' "/proc/$(docker inspect -f '{{.State.Pid}}' "$container")/status")" = 65532 ] || fail "이미지: 사용자가 65532가 아니다"
docker stop "$container" >/dev/null
[ "$(docker inspect -f '{{.State.ExitCode}}' "$container")" = 0 ] || fail "이미지: 종료 코드가 0이 아니다"

say "유닛: Docker 수집"
docker run -d --name "$target" "$image" >/dev/null
mkdir /etc/systemd/system/pulse-server.service.d
printf '[Service]\nSupplementaryGroups=docker\n' >/etc/systemd/system/pulse-server.service.d/docker.conf
echo PULSE_DOCKER_SOCKET=/var/run/docker.sock >>/etc/pulse/server.env
systemctl daemon-reload
systemctl start pulse-server
within 90 docker_up || fail "Docker를 읽지 못한다"
within 90 has_value main container.mem_percent "$target" || fail "실행 중인 컨테이너의 메모리 값이 없다"

say "모두 통과"
