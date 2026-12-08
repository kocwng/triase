# Build dari root repo: docker build -f deploy/Dockerfile -t triase .
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/triase ./cmd/triase

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/triase /triase
# /data dimiliki user nonroot (65532) supaya SQLite bisa menulis
COPY --from=build --chown=65532:65532 /tmp /data
ENV ADDR=:8090 DB_PATH=/data/triase.db LOG_FORMAT=json
EXPOSE 8090
VOLUME /data
USER nonroot
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s CMD ["/triase", "healthcheck"]
ENTRYPOINT ["/triase"]
