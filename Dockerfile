# Kaizen MCP server image. The build context is the directory that holds this file.
# Both base images are pinned by digest. Update a tag and its digest together.

FROM --platform=$BUILDPLATFORM golang:1.27.3-alpine@sha256:fa3d596898d9f126af7c01d14ee7597bab3f39cccf392ef36b69fe77cd681f18 AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod main.go LICENSE ./
COPY internal/mcp/ ./internal/mcp/
# The module has no dependencies, so the build needs no network.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} GOPROXY=off GOFLAGS=-buildvcs=false \
    go build -trimpath -ldflags="-s -w" -o /mcp-server .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
LABEL io.modelcontextprotocol.server.name="io.github.kaizen-ai-systems/mcp-server"
LABEL org.opencontainers.image.title="Kaizen MCP Server"
LABEL org.opencontainers.image.description="MCP server for the Kaizen APIs over stdio."
LABEL org.opencontainers.image.source="https://github.com/kaizen-ai-systems/mcp-server"
LABEL org.opencontainers.image.licenses="MIT"
ENV KAIZEN_API_BASE_URL=https://api.kaizenaisystems.com
COPY --from=build /src/LICENSE /licenses/LICENSE
COPY --from=build /usr/local/go/LICENSE /licenses/go.LICENSE
COPY --from=build /mcp-server /mcp-server
USER 65532:65532
ENTRYPOINT ["/mcp-server"]
