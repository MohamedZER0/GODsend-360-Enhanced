FROM node:24-bookworm-slim@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8 AS web
WORKDIR /src/nas-web
COPY src/nas-web/package*.json ./
RUN --mount=type=secret,id=build_ca if [ -f /run/secrets/build_ca ]; then export NODE_EXTRA_CA_CERTS=/run/secrets/build_ca; fi; npm ci --ignore-scripts --no-audit --no-fund
COPY src/nas-web/ ./
RUN npm run build && npm prune --omit=dev --ignore-scripts --offline --no-audit --no-fund && \
    for dep in node_modules/*; do \
      [ -f "$dep/package.json" ] || continue; \
      echo "$dep" && cat "$dep/LICENSE" || exit 1; \
    done > /web-notices

FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS server
WORKDIR /src/server
ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=local
COPY src/server/ ./
RUN --mount=type=secret,id=build_ca if [ -f /run/secrets/build_ca ]; then export SSL_CERT_FILE=/run/secrets/build_ca; fi; go list -mod=readonly -deps -f '{{if and .Module (not .Module.Main)}}{{.Module.Dir}}{{end}}' ./cmd/godsend-nas >/deps && \
    sort -u /deps >/sorted && cat /usr/local/go/LICENSE > /go-notices && \
    while read -r dep; do \
      [ -n "$dep" ] || continue; echo "$dep"; cat "$dep/LICENSE" || exit 1; \
      if [ -f "$dep/NOTICE" ]; then cat "$dep/NOTICE"; fi; \
    done >>/go-notices
COPY --from=web /src/server/cmd/godsend-nas/web/dist ./cmd/godsend-nas/web/dist
RUN go build -mod=readonly -trimpath -buildvcs=false -o /godsend-nas ./cmd/godsend-nas

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/MohamedZER0/GODsend-360-Enhanced" \
      org.opencontainers.image.licenses="MIT"
COPY LICENSE /licenses/LICENSE
COPY --from=server /go-notices /licenses/go.txt
COPY --from=web /web-notices /licenses/web.txt
COPY --from=server /usr/local/go/lib/time/zoneinfo.zip /zoneinfo.zip
COPY --from=server /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=server --chmod=0755 /godsend-nas /godsend-nas
ENV ZONEINFO=/zoneinfo.zip TMPDIR=/temp
USER 568:568
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s CMD ["/godsend-nas","-healthcheck"]
ENTRYPOINT ["/godsend-nas"]
