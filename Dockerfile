# burrowDB server image: the burrow binary plus the PostgreSQL client tools backups need (pg_dump, pg_restore).
FROM golang:1.27-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
COPY engine/go.mod engine/go.sum ./engine/
COPY dbx/go.mod dbx/go.sum ./dbx/
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go build -ldflags "-s -w -X github.com/test-zeus-ai/burrowdb/internal/server.Version=${VERSION}" -o /out/burrow ./cmd/burrow

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata postgresql17-client \
 && addgroup -S -g 10001 burrow && adduser -S -u 10001 -G burrow -h /home/burrow burrow \
 && mkdir -p /data /pb_hooks /pb_migrations && chown -R burrow:burrow /data /pb_hooks /pb_migrations
COPY --from=build /out/burrow /usr/local/bin/burrow
USER 10001:10001
ENV BURROW_DATA_DIR=/data BURROW_HOOKS_DIR=/pb_hooks BURROW_MIGRATIONS_DIR=/pb_migrations
EXPOSE 8090
HEALTHCHECK --interval=10s --timeout=3s --start-period=20s CMD wget -q -O /dev/null http://127.0.0.1:8090/livez || exit 1
ENTRYPOINT ["burrow"]
CMD ["serve", "--http", "0.0.0.0:8090"]
