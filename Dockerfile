FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/api ./cmd/outbox ./cmd/worker ./cmd/webhook-dispatcher ./cmd/webhook-receiver ./cmd/admin

FROM alpine:3.21
RUN adduser -D -u 10001 app
USER app
COPY --from=build /out/ /usr/local/bin/
EXPOSE 8080
# One image, six binaries: the compose service picks one with `command`.
CMD ["api"]
