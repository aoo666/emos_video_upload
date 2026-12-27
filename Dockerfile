# syntax=docker/dockerfile:1
FROM node:24-alpine AS web
WORKDIR /src/web
RUN corepack enable
COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm run build

FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
ARG VERSION=docker
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /emos-video-upload .

FROM alpine:3.21
RUN apk add --no-cache ffmpeg ca-certificates tzdata \
 && adduser -D -H emos
COPY --from=build /emos-video-upload /usr/local/bin/emos-video-upload
USER emos
WORKDIR /data
VOLUME ["/data"]
EXPOSE 8004
HEALTHCHECK --interval=30s --timeout=5s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8004/healthz || exit 1
ENTRYPOINT ["emos-video-upload", "server"]
