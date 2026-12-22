# One image per mock: docker build --build-arg SERVICE=mock-rest|mock-soap .
FROM golang:1.27-alpine AS build
ARG SERVICE=mock-rest
WORKDIR /src
ENV GOWORK=off CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/mock ./cmd/${SERVICE}

FROM alpine:3.21
RUN adduser -D -u 10001 app
COPY --from=build /out/mock /usr/local/bin/mock
USER app
ENTRYPOINT ["mock"]
