# ---- build
FROM golang:1.27-alpine AS build
WORKDIR /src
ENV GOWORK=off CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/pms-server ./cmd/server

# ---- run
FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 app
COPY --from=build /out/pms-server /usr/local/bin/pms-server
USER app
EXPOSE 8080
ENTRYPOINT ["pms-server"]
