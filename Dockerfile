# The sandbox service: one binary for both roles (control, gateway).
FROM golang:1.27.4 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/sandbox-service ./cmd/sandbox-service

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/sandbox-service /sandbox-service
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s CMD ["/sandbox-service", "-healthcheck"]
ENTRYPOINT ["/sandbox-service"]
