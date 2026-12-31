# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -buildvcs=false -trimpath -ldflags="-s -w" \
    -o /out/llm-wiki ./cmd/llm-wiki

FROM alpine:3.22

RUN apk add --no-cache ca-certificates su-exec \
    && addgroup -S -g 10001 llm-wiki \
    && adduser -S -D -H -u 10001 -G llm-wiki llm-wiki

COPY --from=build /out/llm-wiki /usr/local/bin/llm-wiki
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh /usr/local/bin/llm-wiki

ENV LLM_WIKI_DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["serve", "--data-dir", "/data", "--listen", "0.0.0.0:8080"]
