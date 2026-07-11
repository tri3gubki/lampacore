# SPDX-FileCopyrightText: 2026 TorrPlay
# SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
#
# SPDX-License-Identifier: MIT
#
# Multi-stage build for PalinkaCore (no Next.js client — Palinka-frontend is a separate container).

FROM golang:1.25-alpine AS builder
RUN apk add --no-cache git
WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ENV CGO_ENABLED=0
RUN go build -buildvcs=false -trimpath \
    -ldflags "-s -w \
        -X github.com/tri3gubki/palinkacore/internal/buildinfo.Version=${VERSION} \
        -X github.com/tri3gubki/palinkacore/internal/buildinfo.Commit=${COMMIT} \
        -X github.com/tri3gubki/palinkacore/internal/buildinfo.BuildDate=${BUILD_DATE}" \
    -o /out/palinkacore ./cmd/palinkacore

# --- runtime ---
FROM alpine:3.21
# ffmpeg/ffprobe — серверная склейка внешних рус-озвучек (отдельные .mka в раздаче)
# с видео в единый HLS-поток с выбором дорожки (-c copy, без перекодирования).
RUN apk add --no-cache ca-certificates tzdata wget ffmpeg
COPY --from=builder /out/palinkacore /usr/local/bin/palinkacore
# Дефолт TMDB-ключа — публичный ключ апстрим-движка (открыт в коде
# yumata/lampa-source): серверная агрегация работает и без compose/.env.
ENV PALINKACORE_TMDB_API_KEY=4ef0d7355d9ffb5151e987764708ce96
# Запускаемся под root: bind-mount-ам с хоста требуется write-доступ независимо от UID,
# в homelab контейнер изолирован, выигрыш безопасности от drop-privileges невелик.
# При желании ужесточить — добавить ENTRYPOINT-скрипт с gosu/su-exec.
VOLUME ["/data", "/downloads"]
EXPOSE 8090
# /echo - TorrServer-compat health endpoint, отвечает быстро без работы с БД.
# wget GET (а не --spider, который шлёт HEAD - chi не зарегистрирует HEAD-route).
# 127.0.0.1 (а не localhost) - чтобы wget не пошёл сперва на ::1, которого нет
# (Go-сервер слушает только IPv4 по конфигу `-ipaddr 0.0.0.0`).
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget --quiet --tries=1 -O /dev/null http://127.0.0.1:8090/echo || exit 1
ENTRYPOINT ["/usr/local/bin/palinkacore"]
CMD ["-data-dir", "/data", "-ipaddr", "0.0.0.0", "-port", "8090"]
