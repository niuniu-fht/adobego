FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=0.1.0
ARG BUILD_SHA=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.buildSHA=${BUILD_SHA}" -o /out/adobe2api-go ./cmd/adobe2api

FROM alpine:3.21
RUN addgroup -S -g 10001 adobe2api && adduser -S -D -H -u 10001 -G adobe2api adobe2api \
    && apk add --no-cache ca-certificates tzdata \
    && mkdir -p /app/config /app/data/generated /app/data/tmp \
    && chown -R adobe2api:adobe2api /app
WORKDIR /app
COPY --from=build /out/adobe2api-go /usr/local/bin/adobe2api-go
COPY config/config.example.json /app/config/config.example.json
USER adobe2api
EXPOSE 6001
ENTRYPOINT ["/usr/local/bin/adobe2api-go"]
