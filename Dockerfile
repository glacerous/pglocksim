FROM golang:1.25-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/pglocksim .

FROM postgres:18-alpine
LABEL org.opencontainers.image.source="https://github.com/glacerous/pglocksim" \
      org.opencontainers.image.description="Live PostgreSQL migration lock-queue and table-rewrite simulator for CI" \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /out/pglocksim /usr/local/bin/pglocksim
USER postgres
ENTRYPOINT ["pglocksim"]
