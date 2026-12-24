# make image 로 만든다. 바이너리는 make dist 가 만든 것을 그대로 넣는다.
# 셸이 없고 CA 인증서가 들어 있는 이미지다. 태그 nonroot의 다이제스트로 고정했다.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETARCH
COPY dist/pulse-server-linux-${TARGETARCH} /usr/local/bin/pulse-server
COPY --chown=65532:65532 deploy/state/ /var/lib/pulse/
ENV PULSE_STORAGE_PATH=/var/lib/pulse/pulse.db GOMEMLIMIT=400MiB
USER 65532:65532
VOLUME /var/lib/pulse
ENTRYPOINT ["/usr/local/bin/pulse-server"]
