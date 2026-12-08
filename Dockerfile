FROM node:22-alpine AS frontend

COPY --from=ghcr.io/pnpm/pnpm:12-alpine /opt/pnpm /opt/pnpm
RUN for bin in pnpm pn pnpx pnx; do ln -s "/opt/pnpm/$bin" "/usr/local/bin/$bin"; done

WORKDIR /frontend-build

COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile

COPY web ./
RUN pnpm run build


FROM golang:1.26-alpine AS backend

WORKDIR /backend-build

COPY go.mod go.sum ./
RUN go mod download

COPY main.go ./
COPY cmd ./cmd
COPY internal ./internal
COPY web/embed.go ./web/embed.go
COPY --from=frontend /frontend-build/dist ./web/dist

ENV CGO_ENABLED=0

RUN go build -trimpath -ldflags "-s -w" -o /out/eth-faucet . && \
    go build -trimpath -ldflags "-s -w" -o /out/discord-bot ./cmd/discord-bot


FROM alpine:3.21 AS discord-bot

RUN apk add --no-cache ca-certificates && \
    addgroup -S -g 2000 faucet && \
    adduser -S -G faucet -u 2000 faucet

COPY --from=backend /out/discord-bot /app/discord-bot

USER 2000:2000

ENTRYPOINT ["/app/discord-bot"]


FROM alpine:3.21 AS faucet

RUN apk add --no-cache ca-certificates && \
    addgroup -S -g 2000 faucet && \
    adduser -S -G faucet -u 2000 faucet && \
    mkdir -p /data/faucet && \
    chown -R 2000:2000 /data

COPY --from=backend /out/eth-faucet /app/eth-faucet

ENV FAUCET_DATADIR=/data/faucet \
    FAUCET_SYMBOL=tDMD \
    FAUCET_AMOUNT=0.1 \
    FAUCET_NAME="DMD Diamond Test Network"

VOLUME ["/data"]

USER 2000:2000

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/app/eth-faucet"]
