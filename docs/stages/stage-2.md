# Stage 2: 대시보드

> 상태: **구현 완료** (2026-12-23, [QA 보고서](../qa/stage-2-report.md)). 사용자 승인 2026-12-22. 7장의 질문 6개는 모두 추천안대로 확정했다.

이 문서의 용량·시간 수치는 "측정"이라고 적지 않은 한 모두 **추정 또는 목표값**이다. 외부 사실은 2026-12-22에 확인했고 링크는 8장에 있다.

## 1. 목표

브라우저에서 이 서버의 현재 상태와 최근 1시간·24시간·7일의 추이를 보고, 새로고침 없이 갱신된다.

## 2. 범위 / 범위 밖

**범위**: 현재 값과 수집·저장 상태 화면, uPlot 차트, SSE 실시간 갱신, 기간 선택, 결측·오래된 값·연결 끊김 표시, 접근성, 좁은 화면, 다크 모드

**범위 밖**

- 알림, 임계값, 경고 색(3단계). 화면은 "수집이 되는지"만 판단하고 "값이 높은지"는 판단하지 않는다
- 호스트 목록·선택(4단계), 컨테이너(5단계), 인증·외부 공개(6단계)
- 임의 기간 입력, 차트 확대·이동, 차트 편집, 화면 테마 전환 버튼, 사용자별 설정 저장
- 저장 형식과 기존 `/api/v1/*` 의 변경

## 3. 설계

### 3.1 외부 파일과 CSP

`Content-Security-Policy: default-src 'self'` 를 **그대로 유지한다.** `'unsafe-inline'`, `'unsafe-eval'`, nonce, 해시를 추가하지 않는다.

| 대상 | 확인한 사실 | 판단 |
| --- | --- | --- |
| uPlot 1.6.32 | 배포 파일(`uPlot.iife.min.js`)에 `setAttribute`, `cssText`, `insertRule`, `innerHTML`, `eval`, `new Function` 이 없다. 스타일은 모두 `el.style.속성 = 값` 으로 쓴다 | MDN은 `style` 속성 문자열과 `cssText` 는 막히지만 **`style` 객체의 개별 속성 대입은 막히지 않는다**고 밝힌다. 통과할 것으로 본다. AC13에서 실제로 확인한다 |
| `uPlot.min.css` | `url()`, `@import`, `data:` 없음 | 같은 출처의 `<link>` 로 읽는다 |
| HTMX SSE 확장 2.2.4 | `eval`, `new Function`, `style` 조작이 없다. 내용은 HTMX의 교체 함수로 넣는다 | 통과할 것으로 본다. HTMX 자체는 0단계의 `includeIndicatorStyles`, `allowEval` 설정을 유지한다 |
| SSE 연결, `fetch` | `connect-src` 가 없으면 `default-src` 를 따른다 | `'self'` 로 허용된다 |

지켜야 할 규칙: `style=` 속성, `<style>`, 인라인 `<script>`, `on*=` 속성, `hx-on`, `hx-trigger` 의 조건식(`[...]`)을 쓰지 않는다. 서버가 JavaScript에 넘기는 값은 `data-*` 속성에만 둔다.

**추가할 파일**

| 파일 (`web/static/`) | 버전 | 라이선스 | 출처 | 크기 | SHA-256 (base64, jsDelivr 메타데이터) |
| --- | --- | --- | --- | ---: | --- |
| `uPlot.iife.min.js` | 1.6.32 (2025-03-14) | MIT | `https://cdn.jsdelivr.net/npm/uplot@1.6.32/dist/uPlot.iife.min.js` | 51,081 B | `GcjUxq2Ikpp59K5J1vcWFWbf0Lo9FcxJXpdPeH63jx8=` |
| `uPlot.min.css` | 1.6.32 | MIT | `https://cdn.jsdelivr.net/npm/uplot@1.6.32/dist/uPlot.min.css` | 1,857 B | `32MMao1vjur/JktQ9zzlsRT2Rv/ZoLt08EmwoAE1+gQ=` |
| `htmx-ext-sse.min.js` | 2.2.4 | 0BSD | `https://cdn.jsdelivr.net/npm/htmx-ext-sse@2.2.4/dist/sse.min.js` | 2,853 B | `mKRklt4MNgX7/9zpFnukJ73ZVTGE+D8UnCYYkaksATY=` |
| `LICENSES.txt` | - | - | uPlot `LICENSE` 원문 | - | - |

- **uPlot 확인 방법**: 공식 SRI 해시를 찾지 못했다. npm 레지스트리의 `uplot-1.6.32.tgz` 를 받아 `dist.integrity`(`sha512-KIMVnG68zvu5XXUbC4LQEPnhwOxBuLyW1AHtpm6IKTXImkbLgkMy+jabjLgSLMasNuGGzQm/ep3tOkyTxpiQIw==`)와 대조하고, 압축을 푼 파일이 위 SHA-256과 같은지 확인한 뒤 넣는다.
- **SSE 확장 확인 방법**: HTMX 공식 문서의 SRI `sha384-A986SAtodyH8eg8x8irJnYUk7i9inVQqYigD6qZ9evobksGNIXfeFvDwLSHcp31N` 와 대조한다. 기존 HTMX와 같은 방식이다.
- 계산은 `openssl dgst -sha384 -binary <파일> | openssl base64 -A` 로 하고, 세 파일의 버전·출처·라이선스·SHA-384를 `web/static/README.md` 표에 추가한다.
- uPlot의 MIT 라이선스는 사본에 저작권과 허가 문구를 요구하지만 min 파일의 주석에는 주소와 버전만 있다. 그래서 원문을 `LICENSES.txt` 로 함께 embed한다.
- uPlot의 마지막 릴리스는 약 21개월 전이다. 의존성이 없는 파일 하나라 받아들이고, `app.js` 의 차트 함수 안에서만 호출한다.
- **HTMX는 2.0.11을 유지한다**(0단계의 재검토 항목). npm `latest` 는 여전히 2.0.11이고 2.x는 무기한 지원된다. 4.x는 SSE 사용법이 달라 얻는 것 없이 이전 비용만 든다.

### 3.2 화면 구성

경로는 `/` 하나다. 넓은 화면은 여러 열, 좁은 화면은 같은 순서의 한 열이다.

```text
Pulse  web-1                     실시간 연결됨   [지금 갱신]
------------------------------------------------------------
모든 수집 항목 정상 · 마지막 수집 14:03:20 KST (2초 전)        <- #status 시작
[CPU 12.5 %]  [메모리 41.2 %  6.6 / 16.0 GiB]  [스왑 0.0 %]
디스크     /        62.1 %  =====---   58.2 / 93.7 GiB  정상
           /backup  -                                  실패: 응답 없음
네트워크   eth0     수신 1.2 MiB/s   송신 88.0 KiB/s
수집 상태  CPU 정상 · 메모리 정상 · 디스크 목록 정상 · ...
저장       정상 · 32.0 MiB · 가동 3h12m4s                     <- #status 끝
------------------------------------------------------------
기간  [1시간] 24시간  7일
디스크 [/ v]  네트워크 [eth0 v]  [적용]
CPU 차트 | 메모리·스왑 차트 | 디스크 차트 | 네트워크 차트
```

- **`#status` 만 자동으로 교체한다.** 버튼, 링크, 선택 상자는 그 밖에 두어 교체될 때 키보드 초점을 잃지 않게 한다.
- 디스크 표는 사용률이 높은 순서다. 사용률 막대는 `<meter min="0" max="100" value="62.1">` 를 쓴다. `style` 없이 길이를 표현할 수 있다. 임계값이 없으므로 `low`, `high` 는 지정하지 않는다.
- 크기와 속도는 1,024 단위(KiB, MiB, GiB)로 표시한다.

**기간 선택**: `/?range=1h|24h|7d&disk=<경로>&net=<이름>`. 링크와 `<form method="get">` 만 쓰므로 뒤로 가기와 즐겨찾기가 그대로 동작한다.

| 파라미터 | 규칙 |
| --- | --- |
| `range` | 기본값 `1h`. 다른 값은 400 |
| `disk` | 이 호스트의 디스크 시계열에 없으면 기본값: `/` 가 있으면 `/`, 없으면 첫 번째 |
| `net` | 없으면 기본값: 최근 배치에서 수신+송신이 가장 큰 인터페이스, 배치가 없으면 첫 번째 |
| 그 외, 중복 | 400 (`parseParams` 재사용). 본문은 `text/plain` 이고 입력값을 담지 않는다 |

선택지는 `Store.Series` 로 만든다. 현재 구현은 메모리의 목록만 읽어 저장이 멈춰 있어도 바로 응답한다. 실패하면 선택지 없이 화면을 그린다. 목록은 페이지를 열 때 정해지므로 새 디스크는 새로고침해야 선택지에 나온다(표에는 바로 나온다).

**시계열이 여러 개일 때** (질문 2): 표에는 최대 16개를 모두 보여주고, 차트는 선택한 디스크 1개와 인터페이스 1개만 그린다. 차트의 선은 항상 2개 이하다. 색 16가지를 구분할 필요가 없고, 한 화면의 조회도 6번을 넘지 않는다.

| 차트 | 시계열 | 세로축 |
| --- | --- | --- |
| CPU | 평균(실선). 집계 간격이 수집 주기보다 길면 구간 최대(점선)를 더한다. 평균만 보면 7일 화면에서 급등이 사라지기 때문이다 | 0~100 % 고정 |
| 메모리 | `mem.used_percent`(실선), `swap.used_percent`(점선. 페이지를 열 때 저장된 스왑 시계열이 있으면 서버가 넣는다. 없는 지표를 계속 조회해 콘솔에 404가 쌓이는 것을 막는다) | 0~100 % 고정 |
| 디스크 | 선택한 경로의 `disk.used_percent` | 0~100 % 고정 |
| 네트워크 | 선택한 인터페이스의 수신(실선), 송신(점선) | 0부터 자동 |

**다음 단계와의 관계**: 화면 데이터는 호스트 하나의 값으로 만들므로 4단계에서 `host` 파라미터를 더할 수 있다. 상태 문구를 만드는 곳이 한 곳이라 3단계의 경고도 그곳에 더한다. 지금 이를 위한 코드는 넣지 않는다.

### 3.3 상태별 표시

색은 보조로만 쓰고 **모든 상태를 글자로 적는다.** 항목 상태의 판단은 서버가 한다.

| 상황 | 조건 | 표시 |
| --- | --- | --- |
| 정상 | 항목 `up`, 최근 배치에 값이 있고 오래되지 않음 | 값 + `정상` |
| 수집 중 | 항목 `unknown`, 또는 `up` 인데 값이 없음(CPU·네트워크의 첫 주기) | `-` + `수집 중` |
| 스왑 없음 | swap `up`, 값 없음 | `사용 안 함` |
| 실패 | `down` + `error` | `-` + `실패: 읽기 오류` + 마지막 성공 시각 |
| 시간 초과 | `down` + `timeout` | `-` + `실패: 시간 초과` + 마지막 성공 시각 |
| 멈춤 | `down` + `stuck` | `-` + `실패: 응답 없음(이전 호출이 끝나지 않음)` + 마지막 성공 시각 |
| 마운트 상태 모름 | `disk:/경로` 가 `unknown` | `-` + `확인 불가` |
| 값이 오래됨 | 배치 시각과 현재의 차이가 `3 × 주기` 를 넘거나 `-주기` 보다 작음(시계 역행) | **모든 값을 `-` 로 바꾸고** `수집이 멈췄습니다. 마지막 수집 14:03:20 KST` |
| 저장 실패 | storage `down` | `저장 실패: 디스크 가득 참`(또는 `오류`), 대기 n건, 버림 n건. 현재 값은 계속 표시하고 `차트에는 저장된 값만 나옵니다` 를 덧붙인다 |
| 저장 지연 (검수에서 추가) | storage가 `down` 이 아닌데 대기가 3건을 넘음. 디스크가 응답하지 않으면 저장 호출이 돌아오지 않아 `up` 으로 남는다 | `저장 지연: 대기 n건. 차트에는 저장된 값만 나옵니다` |
| 브라우저 연결 끊김 | 30초 동안 갱신 없음 | `갱신이 끊겼습니다. 아래 값은 14:03:20 기준입니다.` `#status` 를 흐리게 하고 요약과 수치에 취소선 |
| 차트 결측 | API의 `null` | 선을 끊는다. 0이나 직전 값으로 잇지 않는다 |
| 차트에 데이터 없음 | 전부 `null` 또는 404 | 빈 축과 `이 기간에 데이터가 없습니다` |
| 차트 조회 실패 | 503, 504, 네트워크 오류 | 기존 차트를 남기고 `차트 갱신 실패. 14:03:20까지의 데이터입니다` |

- **값은 세 조건을 모두 만족할 때만 보여준다**: 배치가 오래되지 않음, 그 배치에 값이 있음, 항목이 `up`. 지난 값을 현재 값처럼 보여주는 경로가 없다.
- 맨 위 요약은 우선순위대로 하나만 적는다: 오래됨 → 저장 실패 → 저장 지연 → 수집 실패 n건 → 수집 중 → 모두 정상.
- 연결 끊김은 서버가 알려줄 수 없으므로 `app.js` 가 1초마다 마지막 갱신 후 경과를 확인한다. 서버는 늦어도 15초마다 보내므로 30초는 두 번 놓친 시간이다.
- 시각은 서버가 설정 타임존으로 만든 문자열을 쓰고 브라우저의 시계를 섞지 않는다. 경과(30초) 판정에만 브라우저 시계의 차이를 쓴다.

### 3.4 데이터 흐름

```text
collector → Writer.Enqueue → 대기열 → bbolt
                 └ 최근 배치 1개를 메모리에 보관 ─┐
Collector.Status, Writer.Status ───────────────────┴→ web.StatusData → HTML 조각
브라우저:  GET /        → 전체 화면 (현재 값 포함)
           GET /events  → SSE. 바뀌면 HTML 조각 → HTMX가 #status 교체
                              └→ app.js 가 차트를 다시 읽을 때인지 판단
           GET /api/v1/query (기존 API, 한 번에 하나씩) → uPlot
```

**현재 값**: 1단계 상태에는 값이 없다. DB에서 매번 읽으면 연결마다 최대 85번 조회하므로, `Writer` 가 마지막으로 받은 배치를 기억한다. 저장이 실패해도 현재 값은 볼 수 있다.

```go
// internal/storage: 마지막으로 받아들인 배치. 받은 쪽은 고치지 않는다.
func (w *Writer) Latest() (Batch, bool)

// internal/web
type StatusData struct {
	Collectors []collector.ProbeStatus
	Storage    storage.WriterStatus
	Latest     storage.Batch // 없으면 At이 zero
}

type Deps struct {
	// 기존 항목 유지
	Done <-chan struct{} // 닫히면 SSE 연결을 끝낸다. 필수
}
```

- `Collector` 는 주기마다 새 슬라이스를 만들고 넘긴 뒤 고치지 않으므로 배치를 복사하지 않고 함께 읽어도 된다. 이 전제를 `Latest` 의 주석에 적는다.
- 새 조회 API는 만들지 않는다. 차트는 기존 `/api/v1/query` 로 충분하다.

**차트 갱신**

1. `app.js` 는 `#status` 안의 `data-now`(서버의 Unix 초)와 `data-saved`(마지막 저장 성공)를 읽는다. 브라우저 시계가 틀려도 구간이 어긋나지 않는다.
2. `to = data-now + 1초`, `from = to - 기간` 으로 정하고 화면의 모든 조회에 같은 값을 쓴다. 그래야 수신·송신의 `t` 배열이 같다. `step` 은 서버의 자동 값에 맡긴다.
3. `floor(data-saved ÷ step_seconds)` 가 바뀌었을 때만 전체를 다시 읽는다. 10초 주기에서 1시간 화면은 10초, 24시간은 2분, 7일은 10분마다다. 저장이 멈춰 이 값이 그대로여도 `max(3 × step, 60초)` 가 지나면 다시 읽어 오른쪽이 비어 가는 것을 보여준다. 점을 덧붙이는 방식은 집계 중인 마지막 구간을 따로 처리해야 해서 쓰지 않는다.
4. **탭마다 조회를 하나씩 차례로 보낸다.** 서버의 동시 조회 상한(4)을 탭 하나가 차지하지 않는다. 503이면 1초 뒤 한 번 더 시도하고, 조회마다 10초의 제한 시간을 둔다. 갱신이 진행 중이면 새 갱신은 시작하지 않는다.
5. 가로축은 데이터가 아니라 `from`~`to` 로 고정한다. 최근에 수집이 멈췄으면 오른쪽이 비어 보인다.
6. 화면이 숨어 있으면(`document.hidden`) 차트를 다시 읽지 않고, 다시 보일 때 확인한다.

### 3.5 SSE

**`GET /events`**: `text/event-stream`, `Cache-Control: no-store`. 이벤트는 `status` 한 종류이고 데이터는 `/fragments/status` 와 같은 HTML이다. 연결하면 바로 한 번 보낸다.

```text
retry: 2000

event: status
data: <div data-now="1797915622" data-saved="1797915620">...</div>

```

HTML에 줄바꿈이 있으면(마운트 경로에 들어갈 수 있다) 줄마다 `data: ` 를 붙인다. CR, LF, CRLF를 모두 줄 경계로 처리한다.

**수집·저장과 분리**: 구독 목록이나 채널을 만들지 않는다. 연결마다 요청 핸들러 고루틴이 **1초마다 `Status()` 를 읽어** 비교하고, 다음 중 하나면 보낸다.

- 저장의 `LastSuccess`, `State`, `Reason` 이 바뀜
- 최근 배치의 시각이 바뀜(구현 중 추가). 저장이 실패하는 동안에도 현재 값이 갱신되게 한다. 저장이 다음 확인 때 끝나면 한 주기에 두 번 보낸다
- 수집 항목의 목록, `State`, `Reason` 이 바뀜
- 마지막 전송 후 15초가 지남. 경과 시간을 갱신하고 연결을 유지하는 역할도 한다

수집과 저장은 SSE의 존재를 모르고, 잠금은 상태를 복사하는 동안만 잡는다. 느린 브라우저는 자기 핸들러만 늦춘다. 새 고루틴도 없다. 대신 반영이 최대 1초 늦다.

| 문제 | 처리 |
| --- | --- |
| **연결 수** | 전체 **4개**. 넘으면 503 `Retry-After: 5`. 브라우저는 HTTP/1.1에서 출처당 연결이 6개라 SSE가 6개를 모두 차지하면 차트 조회가 영원히 기다린다. 4개로 막으면 한 브라우저에 최소 2개가 남는다 |
| 상한을 넘은 탭 | 확장이 0.5초에서 64초까지 간격을 늘리며 다시 연결한다. 30초 뒤 `갱신이 끊겼습니다` 와 함께 다른 탭을 닫거나 `지금 갱신` 을 누르라고 안내한다 |
| **쓰기 제한 시간 충돌** | `WriteTimeout`(15초)은 그대로 두고, `http.ResponseController` 로 전송할 때마다 `SetWriteDeadline(현재 + 5초)` 를 새로 건다. 이미 지난 제한은 늘릴 수 없으므로 **전송이 끝나면 제한을 해제**(zero)하고 다음 전송 직전에 다시 건다 |
| 읽기 제한 시간 | 조정하지 않는다. Go 1.27.5는 본문 없는 요청의 핸들러를 부르기 전에 읽기 제한을 해제한다(`startBackgroundRead`). AC6에서 40초 연결로 확인한다 |
| **느린 클라이언트** | 5초 안에 쓰지 못하면 연결을 끊고 자리를 돌려준다. 이벤트는 작아서 읽지 않는 클라이언트도 커널 버퍼가 찰 때까지는 한동안 남는다. 그동안에도 연결 1개만 차지한다 |
| 쌓임 | 보낼 것을 쌓지 않는다. 막혀 있던 동안의 변화는 다음 전송의 최신 상태 하나로 합쳐진다 |
| **서버 종료** | `cmd` 가 `Done` 에 `ctx.Done()` 을 넘긴다. 신호를 받으면 SSE 핸들러가 바로 반환하고, `Shutdown` 은 일반 요청만 기다린다. 이 처리가 없으면 SSE 때문에 매번 10초를 기다리고 코드 1로 끝난다. 전체 요청의 ctx를 취소하는 `BaseContext` 는 진행 중인 요청까지 끊으므로 쓰지 않는다 |
| 종료와 막힌 쓰기가 겹침 | 최대 5초를 더 기다린다. `shutdown_timeout` 이 그보다 짧으면 지금처럼 강제로 닫고 코드 1이다 |
| 브라우저가 떠남 | 요청 ctx가 취소되어 바로 끝난다 |
| 서버 재시작 | 브라우저 또는 확장이 다시 연결하고 현재 상태를 처음부터 받는다. 놓친 이벤트를 재전송할 필요가 없어 이벤트 ID를 쓰지 않는다 |
| 외부 웹페이지의 연결 | Host 검증은 `http://127.0.0.1:8080/events` 를 직접 여는 외부 페이지를 막지 못한다. 내용은 CORS로 읽을 수 없지만 자리 4개를 차지할 수 있다. `Sec-Fetch-Site` 가 있고 `same-origin`, `none` 이 아니면 403으로 거부한다. 헤더가 없으면(curl) 허용한다 |

`/events` 는 조회 상한(`limitQueries`)과 별도로 센다. HTMX 연결은 다음과 같다.

```html
<div hx-ext="sse" sse-connect="/events">
  <section id="status" sse-swap="status">...</section>
</div>
<button id="refresh" type="button" hx-get="/fragments/status" hx-target="#status">지금 갱신</button>
```

기존의 5초 주기 요청(`hx-trigger="every 5s"`)은 없앤다. `/fragments/status` 는 수동 갱신과 확인용으로 유지한다.

### 3.6 `app.js`

직접 쓰는 유일한 JavaScript다. 빌드 과정이 없으므로 브라우저가 바로 실행하는 문법으로 쓴다. **250줄을 넘지 않는 것을 목표로 하고, 상태 판단은 서버에 둔다.**

1. 차트 생성, 순차 조회, `setData`
2. 갱신 시점 판단. SSE는 `htmx:sseMessage`, 버튼은 `htmx:afterRequest` 로 알고 같은 함수를 부른다. 여러 번 불러도 결과가 같다
3. 연결 끊김 표시, 요약 문구 읽어 주기(3.7)
4. 크기 변경(`ResizeObserver` → `setSize`), 색 모드 변경

uPlot 설정에서 정한 것:

- **결측**: `spanGaps: false`. 앞뒤가 모두 `null` 인 점 하나는 선으로 그려지지 않는다(uPlot 소스에서 확인). `points.filter` 로 이런 점만 골라 점으로 표시한다. 점이 드물어 uPlot이 모든 점을 그릴 때는 그대로 둔다.
- 수집 주기를 60초에서 5초로 줄인 직후 1시간 화면은 예전 구간이 선 대신 점으로 보인다. 최대 1시간 뒤 사라지므로 받아들인다.
- **타임존**: `<main data-timezone="Asia/Seoul">` 을 `uPlot.tzDate` 에 넘겨 눈금을 정하고, 글자는 `Intl.DateTimeFormat('ko-KR', {timeZone})` 로 만든다. `tzDate` 는 모르는 이름에 예외를 던지므로 시작할 때 한 번 시험하고, 실패하면 UTC로 바꾸고 차트 제목에 `UTC` 를 표시한다.
- `time.LoadLocation` 은 `Local` 도 받아들이지만 브라우저에는 없는 이름이다. 설정 검증에서 거부한다(질문 6).
- 범례는 uPlot 기본 범례를 쓰고, 점선인 선은 범례 표시도 점선으로 지정한다.

### 3.7 접근성, 좁은 화면, 다크 모드

| 항목 | 처리 |
| --- | --- |
| 키보드 | 링크, `<button>`, `<select>` 만 쓴다. 순서는 화면 순서와 같고 `:focus-visible` 테두리를 지우지 않는다. 선택 상자는 값이 바뀌어도 이동하지 않고 `적용` 버튼으로 보낸다 |
| 현재 기간 | `aria-current="page"` 와 밑줄·굵기 |
| 색 | 상태는 글자, 선은 실선·점선과 범례로 구분한다. 색만으로 구분하는 것이 없다(WCAG 1.4.1) |
| 스크린 리더 | `#status` 에는 `aria-live` 를 달지 않는다. 10초마다 전체를 읽게 되기 때문이다. 화면 밖의 `role="status"` 한 곳에 요약 문구와 연결 상태를, **문구가 바뀌었을 때만** 넣는다. 경과 시간은 이 문구에서 뺀다 |
| 차트의 글자 대안 | 차트마다 `<figure>` 와 제목, 아래에 `평균 12.5 %, 최대 87.0 %, 최근 13.1 %, 데이터 없는 구간 2곳` 을 글자로 적는다. 커서로 값 하나씩 읽는 기능은 마우스·터치만 지원한다(남는 한계) |
| 표 | `<caption>`, `<th scope>`. 긴 경로는 줄바꿈한다 |
| 좁은 화면 | CSS grid `repeat(auto-fit, minmax(min(100%, 22rem), 1fr))`. 폭 360px에서 가로 스크롤이 없어야 한다. 차트 높이는 200px 고정 |
| 다크 모드 | `prefers-color-scheme` 으로 CSS 변수를 바꾼다. 캔버스는 CSS를 따르지 않으므로 `app.js` 가 변수 값을 읽어 색으로 쓰고, 모드가 바뀌면 차트를 다시 만든다. 본문 대비는 4.5:1, 선은 3:1 이상 |
| JavaScript 꺼짐 | 현재 값과 상태는 서버가 그린 대로 보인다. `<noscript>` 로 차트와 자동 갱신이 안 된다고 알린다 |

### 3.8 파일별 변경

| 파일 | 변경 |
| --- | --- |
| `internal/storage/writer.go` | `Latest()` 추가. `Enqueue` 가 받아들인 배치를 `mu` 안에서 기억한다 |
| `internal/web/handler.go` | `Deps.Done`, `StatusData.Latest` 추가. `/events` 등록. `index` 가 파라미터와 선택지를 처리한다. 기존 `statusData` 와 `status()` 는 `dashboard.go` 로 옮긴다 |
| `internal/web/dashboard.go` (신규) | `StatusData` 와 현재 시각을 화면용 값으로 바꾸는 함수(3.3의 판단 전부), 기간·선택지 처리, 단위 표기 |
| `internal/web/events.go` (신규) | SSE 핸들러, 연결 상한, 변화 비교, 이벤트 형식 |
| `internal/web/index.templ`, `index_templ.go` | 3.2의 화면. 생성 파일은 `make generate` 로 만든다 |
| `internal/web/server.go`, `host.go`, `api.go` | 바꾸지 않는다 |
| `cmd/pulse-server/main.go` | `Done: ctx.Done()`, `pipeline.status()` 에 `Latest` |
| `internal/config/config.go` | `display.timezone` 의 `Local` 거부 |
| `web/static/` | 3.1의 파일 4개, `app.js` 추가. `app.css`, `README.md` 수정 |
| `web/embed.go` | `static/*.txt` 추가. `README.md` 는 계속 제외 |
| 테스트 | `Deps` 필수 항목, 경로 표, 정적 파일, 타임존, SSE 종료 테스트 추가. "가동 시간" 을 찾는 기존 테스트는 문구에 맞춘다 |
| `Makefile`, `go.mod`, `.golangci.yml`, 저장 형식 | 바꾸지 않는다. **새 Go 의존성은 없다** |
| `README.md` | 구현 후 화면 설명과 진행 상황 갱신 |

새 설정 항목은 없다. 연결 상한과 전송 간격은 상수로 둔다.

### 3.9 테스트 전략

| 대상 | 방법 |
| --- | --- |
| 상태별 표시 | 3.3의 행마다 `StatusData` 를 만들어 HTML을 확인하는 테이블 테스트. 오래된 값이 HTML에 **없는지**도 확인 |
| SSE 시간 동작 | `testing/synctest` 와 쓰기 제한을 기록하는 가짜 `ResponseWriter`. 15초 유지, 변화 감지, 제한 시간 갱신 |
| SSE 연결 | 실제 루프백 서버: 상한, 자리 반환, `WriteTimeout` 초과 유지, 종료. 느린 클라이언트는 쓰기가 막히다 제한 시간에 실패하는 가짜 `ResponseWriter` 로 재현 |
| 인라인 코드 없음 | 렌더링한 HTML에 `style=`, `<style`, 내용 있는 `<script>`, `on*=` 이 없는지 확인 |
| 마운트 경로의 특수 문자 | `<script>`, 따옴표, 줄바꿈이 든 경로가 이스케이프되고 이벤트가 깨지지 않는지 |
| `app.js` | 자동 테스트가 없다(질문 5). AC의 [브라우저] 항목으로 확인 |

## 4. 작업 분할

작업마다 반나절 이내이고, 해당 테스트를 포함한다.

| 작업 | 내용 | 의존 |
| --- | --- | --- |
| T1 | 외부 파일 3개와 라이선스 추가, 체크섬 확인, embed. 임시 화면에서 **현재 CSP로 uPlot과 SSE 확장이 오류 없이 도는지 먼저 확인** | 승인 |
| T2 | `Writer.Latest`, `StatusData.Latest`, `cmd` 연결, `Local` 거부 | 승인 |
| T3 | `dashboard.go`: 상태 판단, 단위, 기간·선택지 | T2 |
| T4 | templ 화면, CSS(좁은 화면, 다크 모드) | T3 |
| T5 | `/events`: 상한, 전송, 제한 시간, 종료, HTMX 연결 | T2, T4 |
| T6 | `app.js` 차트: 조회, 결측, 타임존, 크기, 색 | T1, T4 |
| T7 | `app.js` 갱신: SSE 연동, 끊김 표시, 읽어 주기 | T5, T6 |
| T8 | 전체 연결 테스트, 자원 측정, README | T7 |

**T1에서 CSP 오류가 나오면 CSP를 풀지 않고 설계로 되돌아온다.**

## 5. 완료 기준

전제: 저장소 루트에서 실행하고 `make tools`, `make build` 를 마쳤다. 서버는 임시 폴더의 DB, `PULSE_HOST_NAME=qa`, `PULSE_LISTEN=127.0.0.1:18080` 으로 띄운다. `B=http://127.0.0.1:18080`. 테스트 이름은 이 표대로 만들고 `no tests to run` 이면 실패다. **[브라우저]** 는 사람 또는 브라우저 자동화 도구로 확인하고 브라우저 이름과 버전을 기록한다. 확인하지 못했으면 통과로 세지 않는다.

| AC | 명령·입력 | 기대 결과 |
| --- | --- | --- |
| AC1 | `make lint`, `make test`, `make generate-check`, `CGO_ENABLED=0 GOOS=linux` 의 amd64·arm64 빌드 | 모두 코드 0, 지적·레이스 0건. `git diff go.mod` 변경 없음 |
| AC2 외부 파일 | 외부 파일 3개(uPlot 2개, SSE 확장)에 `openssl dgst -sha256 -binary <파일> \| openssl base64 -A`. SSE 확장은 `-sha384` 도 | 3.1의 값과 일치. `web/static/README.md` 에 버전·출처·라이선스·SHA-384 기재. `curl $B/static/LICENSES.txt` 에 uPlot 저작권 문구 |
| AC3 CSP | `curl -sD- $B/`, `$B/events`, `$B/static/app.js`. `/` 본문을 검사 | CSP가 정확히 `default-src 'self'`. `style=`, `<style`, 인라인 `<script>`, `on*=`, 외부 주소의 `src`·`href` 0개 |
| AC4 상태 표시 | `go test -race -count=1 -run '^TestDashboard' -v ./internal/web` | 통과. 3.3에서 서버가 판단하는 모든 행, `3 × 주기` 의 1초 전후, 시계 역행, 오래된 값이 HTML에 없음, 특수 문자 경로 포함 |
| AC5 실제 실패 | macOS에서 `PATH=/nonexistent`, 바이너리는 절대 경로로 실행하고 25초 뒤 `curl $B/fragments/status` | 200. 네트워크에 `실패: 읽기 오류`, CPU·메모리·디스크는 값 표시 |
| AC6 SSE 유지 | `curl -sN -D- --max-time 40 $B/events` (10초 주기) | 200, `text/event-stream`. 첫 이벤트 1초 이내. 40초 동안 끊기지 않고(curl 코드 28) `event: status` 4개 이상. `WriteTimeout` 15초를 넘겨도 유지 |
| AC7 연결 상한 | `curl -sN $B/events` 4개를 띄운 채 5번째 요청, `/api/v1/query?metric=cpu.usage_percent` 요청. 1개를 끊고 다시 요청 | 5번째는 503과 `Retry-After`. 조회는 200. 끊은 뒤 2초 안에 새 연결 200 |
| AC8 종료 | SSE 4개가 연결된 상태에서 SIGINT, 따로 SIGTERM | 2초 안에 코드 0, 로그 순서 `shutdown started` → `http server stopped` → `shutdown complete`. 진행 중인 일반 요청은 끝까지 응답(기존 `TestServeFinishesInFlightRequest`) |
| AC9 느린 클라이언트 | `go test -race -count=1 -run '^TestEvents' -v ./internal/web`. 따로 `curl -sN` 하나를 `kill -STOP` 하고 60초 뒤 `/api/v1/status` | 테스트 통과: 막힌 쓰기가 5초에 끝나고 자리가 반환됨, 여러 줄 데이터 형식, 15초 유지 전송. 실제 서버는 `queued_batches` 0, 저장 `up`, CPU 점이 6개 이상 늘어남 |
| AC10 외부 요청 | `curl -H 'Host: evil.example' $B/events`, `curl -H 'Sec-Fetch-Site: cross-site' $B/events` | 421, 403. 둘 다 지표 없음 |
| AC11 파라미터 | `/?range=2h`, `/?x=1`, `/?range=1h&range=7d`, `/?disk=/none`, `PULSE_TIMEZONE=Local` | 앞의 셋은 400이고 입력값 없음. 넷째는 200과 기본 디스크. 다섯째는 종료 코드 2 |
| AC12 자원 | 빈 DB, `curl -sN` 4개를 붙이고 5분 실행 후 SIGINT(1단계 AC12와 같은 측정). 따로 7일 주입 DB로 **[브라우저]** 7일 화면을 1개 열고 5분 | 두 경우 모두 CPU 1% 미만(코어 1개 기준). 최대 RSS는 앞이 50 MB, 뒤가 150 MB 이하 |
| AC13 **[브라우저]** 차트와 CSP | 7일 주입 DB(`-host qa -days 7 -series 50`)로 1시간·24시간·7일 화면을 차례로 연다 | 콘솔 오류 0건(CSP 포함). CPU·디스크 차트가 요청 후 1초 안에 그려짐. 24시간·7일에 CPU 최대 점선. 요청은 한 탭에서 동시에 1개, 모두 같은 출처 |
| AC14 **[브라우저]** 결측 | `-end` 를 20분 전으로 주입한 DB로 서버를 켜고 1시간 화면을 2분 동안 본다. 2분 뒤 서버를 끄고 1분 뒤 다시 켠다 | 주입 끝과 서버 시작 사이의 20분이 비어 있고 선이 이어지지 않음. 재시작 구간도 끊김. 글자 요약의 결측 구간 수가 화면과 일치 |
| AC15 **[브라우저]** 실시간 | 1시간 화면을 60초 본다 | 전체 새로고침 없이 값과 차트가 5회 이상 갱신됨. 저장 후 2초 안에 표시. 선택 상자의 초점이 유지됨 |
| AC16 **[브라우저]** 끊김과 복구 | 화면을 연 채 서버를 끄고 40초 뒤 다시 켠다 | 35초 안에 끊김 문구와 기준 시각, 값이 흐려지고 취소선. 재시작 후 70초 안에 저절로 복구. 콘솔에 연결 실패 외의 오류 없음 |
| AC17 **[브라우저]** 탭 5개 | 같은 화면을 5개 연다 | 5번째도 화면과 차트가 나오고, 끊김 안내가 나오며, `지금 갱신` 이 동작함. 탭 하나를 닫으면 70초 안에 실시간으로 바뀜 |
| AC18 **[브라우저]** 타임존 | `PULSE_TIMEZONE=America/New_York`, 브라우저는 다른 타임존 | 시각과 차트 축이 모두 뉴욕 시간. `/api/v1/status` 는 UTC |
| AC19 **[브라우저]** 접근성·화면 | 마우스 없이 기간·디스크·네트워크 변경과 수동 갱신. 폭 360px. 다크 모드 전환. 흑백 보기. JavaScript 끔 | 모두 키보드로 가능하고 초점이 보임. 가로 스크롤 없음. 차트 색이 새로고침 없이 바뀌고 글자가 읽힘. 흑백에서도 상태와 선이 구분됨. JavaScript 없이 현재 값과 안내가 보임 |

기록만 하는 항목: 바이너리 크기 증가, `app.js` 줄 수, `/fragments/status` 크기, 7일 화면의 조회 6회 총 시간, 지원을 확인한 브라우저.

## 6. 리스크와 미확인

| 리스크 | 대응 |
| --- | --- |
| **SSE가 서버 종료를 매번 실패로 만듦** | `Done` 으로 먼저 끝낸다. AC8 |
| **`WriteTimeout` 이 SSE를 15초마다 끊음** | 전송마다 제한을 새로 건다. AC6 |
| **지난 값을 현재 값으로 오해함** | 서버(배치 나이)와 브라우저(마지막 갱신) 양쪽에서 판단한다. AC4, AC16 |
| `app.js` 의 오류를 자동으로 잡지 못함 | 판단을 서버에 두어 코드를 작게 유지하고 AC13~AC19로 확인한다. 이후 수정할 때마다 같은 확인이 필요하다 |
| 탭을 5개 이상 열면 일부가 실시간이 아님 | 이유와 방법을 안내한다. 숨은 탭도 연결을 유지하므로 상한을 차지한다 |
| 마운트 경로를 이용한 HTML 삽입 | templ의 자동 이스케이프만 쓰고 `templ.Raw` 를 쓰지 않는다. `app.js` 는 `textContent` 만 쓴다. CSP가 한 번 더 막는다 |
| 24시간·7일의 평균이 급등을 숨김 | CPU는 구간 최대를 함께 그린다. 네트워크는 평균만 보이며 API의 `max` 로 확인할 수 있다 |
| 보존 기간이 7일보다 짧으면 7일 화면이 일부만 참 | 가로축을 고정해 빈 부분이 그대로 보인다 |
| uPlot 개발이 뜸함 | 파일을 고정하고 사용 지점을 한 곳에 모은다 |

**미확인**

- 실제 브라우저에서 uPlot과 SSE 확장이 현재 CSP로 오류 없이 도는지. 소스와 MDN으로만 확인했다. CSP 명세 본문의 해당 조항은 찾지 못했다. T1에서 가장 먼저 확인한다.
- uPlot 저장소의 CSP 관련 이슈는 검색 결과가 0건이었다. 문제가 없다는 근거는 아니다.
- `points.filter` 로 외딴 점만 그리는 동작. 타입 정의와 소스로 가능하다고 판단했다.
- 브라우저별 SSE 재연결 간격과 503 뒤의 동작. 명세상 200이 아니면 재연결하지 않고, 확장이 이어받는다.
- 숨은 탭이나 절전 상태에서 브라우저가 SSE를 끊는 시점. 끊겨도 다시 보일 때 끊김으로 표시된 뒤 복구된다.
- Safari와 모바일 브라우저, 실제 스크린 리더.
- SSE와 화면의 실제 CPU·메모리 사용량(AC12), Linux에서의 측정.

## 7. 결정 사항 (2026-12-22, 추천안대로 확정)

모든 추천안은 `CLAUDE.md` 의 규칙을 바꾸지 않고, 저장 형식과 공개 API도 건드리지 않아 나중에 되돌리기 쉽다.

| # | 질문 | 결정 | 근거와 대안 | `CLAUDE.md` 변경 | 되돌리기 어려움 |
| --- | --- | --- | --- | --- | --- |
| 1 | SSE를 HTMX 공식 확장으로 받을지, 브라우저의 `EventSource` 를 직접 쓸지 | **HTMX SSE 확장** | 기술 스택의 "HTMX (부분 갱신, SSE)" 에 그대로 맞고 재연결이 들어 있다. 2.9 KB 파일 하나가 는다. 직접 쓰면 파일은 줄지만 재연결 코드를 우리가 맡는다. 서버 쪽은 두 방법이 같다 | 추천안: 없음. 대안: 해석에 따라 문구 확인 필요 | 아니요 |
| 2 | 디스크·네트워크가 여러 개일 때 차트 표시 | **표에는 모두, 차트는 선택한 1개** | 최대 16개라 색으로 구분하기 어렵고 조회가 6회로 끝난다. 대안은 한 차트에 모두 겹치기다. 비교는 쉽지만 여러 시계열을 한 번에 주는 API와 선 켜고 끄기가 필요하다 | 없음 | 아니요. URL의 `disk`, `net` 만 유지하면 된다 |
| 3 | 실시간 연결 상한 | **서버 전체 4개, 넘으면 안내와 수동 갱신** | 브라우저의 출처당 6개 제한에서 조회용 2개를 남긴다. 혼자 보는 로컬 화면에는 충분하다. 대안은 숨은 탭의 연결을 끊는 것인데 `app.js` 가 확장의 연결을 직접 다뤄야 한다. 실제로 불편하면 추가한다 | 없음 | 아니요. 6단계에서 외부에 공개할 때 다시 정한다 |
| 4 | 긴 기간에서 CPU 최대값도 그릴지 | **CPU만 그린다** | 7일 화면의 점 하나는 10분 평균이라 짧은 급등이 사라진다. API가 이미 `max` 를 준다. 모든 차트에 넣으면 네트워크가 선 4개가 된다 | 없음 | 아니요 |
| 5 | `app.js` 를 자동으로 테스트할지 | **이번에는 브라우저에서 직접 확인** | Node.js 없이 하려면 헤드리스 브라우저를 조종하는 Go 의존성과 Chrome 설치가 필요하다. 코드가 250줄을 크게 넘거나 같은 문제가 반복되면 도입한다. 그때까지 화면을 고칠 때마다 수동 확인이 든다 | 없음 | 아니요 |
| 6 | `display.timezone: Local` 을 거부할지 | **거부한다** | 지금은 받아들이지만 브라우저가 모르는 이름이라 축이 UTC로 바뀐다. 문서는 처음부터 IANA 이름만 허용한다고 적었다. 이 값을 쓰던 설정은 실행되지 않고 고칠 키를 알려준다 | 없음 | 아니요 |

## 8. 근거 링크 (모두 2026-12-22 확인)

- uPlot 1.6.32: [릴리스](https://github.com/leeoniya/uPlot/releases), [npm 메타데이터](https://registry.npmjs.org/uplot/latest), [파일 해시](https://data.jsdelivr.com/v1/packages/npm/uplot@1.6.32?structure=flat), [LICENSE](https://raw.githubusercontent.com/leeoniya/uPlot/1.6.32/LICENSE), [배포 파일](https://cdn.jsdelivr.net/npm/uplot@1.6.32/dist/uPlot.iife.min.js), [CSS](https://raw.githubusercontent.com/leeoniya/uPlot/1.6.32/dist/uPlot.min.css), [타입 정의](https://raw.githubusercontent.com/leeoniya/uPlot/1.6.32/dist/uPlot.d.ts), [선 그리기](https://raw.githubusercontent.com/leeoniya/uPlot/1.6.32/src/paths/linear.js), [기본 옵션](https://raw.githubusercontent.com/leeoniya/uPlot/1.6.32/src/opts.js), [tzDate](https://raw.githubusercontent.com/leeoniya/uPlot/1.6.32/src/fmtDate.js)
- HTMX: [SSE 확장 문서와 SRI](https://htmx.org/extensions/sse/), [확장 소스](https://cdn.jsdelivr.net/npm/htmx-ext-sse@2.2.4/dist/sse.js), [npm 메타데이터](https://registry.npmjs.org/htmx-ext-sse/latest), [파일 해시](https://data.jsdelivr.com/v1/packages/npm/htmx-ext-sse@2.2.4?structure=flat), [LICENSE](https://cdn.jsdelivr.net/npm/htmx-ext-sse@2.2.4/LICENSE), [htmx.org 태그](https://registry.npmjs.org/htmx.org), [4.0 공지](https://four.htmx.org/announcements/2026-08-28-htmx-4.0.0-is-released)
- CSP: [MDN style-src](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Content-Security-Policy/style-src), [MDN connect-src](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Content-Security-Policy/connect-src)
- SSE: [WHATWG 명세](https://html.spec.whatwg.org/multipage/server-sent-events.html)(재연결 조건, 약 15초마다 주석 전송 권고), [MDN EventSource](https://developer.mozilla.org/en-US/docs/Web/API/EventSource)(HTTP/1.1에서 6개 제한)
- Go: [net/http](https://pkg.go.dev/net/http), [server.go 1.27.5](https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go), [responsecontroller.go 1.27.5](https://github.com/golang/go/blob/go1.27.5/src/net/http/responsecontroller.go)(동작은 설치된 1.27.5 소스에서 확인), [time.LoadLocation](https://pkg.go.dev/time#LoadLocation)
- 보안·접근성: [MDN Sec-Fetch-Site](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Sec-Fetch-Site), [WCAG 1.4.1](https://www.w3.org/WAI/WCAG22/Understanding/use-of-color.html)
