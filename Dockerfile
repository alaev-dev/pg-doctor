FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/pg-doctor ./cmd/pg-doctor

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/pg-doctor /pg-doctor
LABEL io.modelcontextprotocol.server.name="io.github.alaev-dev/pg-doctor" \
      org.opencontainers.image.source="https://github.com/alaev-dev/pg-doctor" \
      org.opencontainers.image.description="Read-only PostgreSQL diagnostics for AI agents (MCP server)" \
      org.opencontainers.image.licenses="MIT"
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/pg-doctor"]
