# Production image: one container serves the API and the UI.
#   docker build -t pms .
#   docker run -p 8080:8080 --env-file .env pms      -> http://localhost:8080
# The UI is built into /srv/ui and served by the Go server (UI_DIR) as a
# single-page app; /api/* is the API. No nginx or separate UI deployment.

# ---- UI
FROM node:22-alpine AS ui
WORKDIR /ui
COPY pms-ui/package.json pms-ui/package-lock.json ./
RUN npm ci
COPY pms-ui/ ./
# same origin: the UI calls /api on the server that serves it
ENV VITE_API_URL=
RUN npm run build

# ---- server
FROM golang:1.27-alpine AS server
WORKDIR /src
ENV GOWORK=off CGO_ENABLED=0
COPY pms-back/go.mod pms-back/go.sum ./
RUN go mod download
COPY pms-back/ ./
RUN go build -trimpath -ldflags="-s -w" -o /out/pms-server ./cmd/server

# ---- run
FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 app
COPY --from=server /out/pms-server /usr/local/bin/pms-server
COPY --from=ui /ui/dist /srv/ui
ENV UI_DIR=/srv/ui APP_ENV=production
USER app
EXPOSE 8080
ENTRYPOINT ["pms-server"]
