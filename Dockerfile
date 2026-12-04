# ---- build: Sauron server + Nazgul agents for every platform ----
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
RUN go mod download && go mod verify
ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /out/sauron ./cmd/sauron
RUN set -e; \
    for t in linux/amd64 linux/arm64 linux/arm linux/386 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64 freebsd/amd64; do \
      os=${t%/*}; arch=${t#*/}; ext=""; [ "$os" = windows ] && ext=.exe; \
      echo "building nazgul-$os-$arch$ext"; \
      GOOS=$os GOARCH=$arch GOARM=7 go build -trimpath -ldflags="-s -w" -o /out/bin/nazgul-$os-$arch$ext ./cmd/nazgul; \
    done

# ---- runtime ----
FROM alpine:3
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/sauron /app/sauron
COPY --from=build /out/bin /app/bin
ENV PORT=8080 DATA_DIR=/data BIN_DIR=/app/bin POLL_INTERVAL=2s
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/app/sauron"]
