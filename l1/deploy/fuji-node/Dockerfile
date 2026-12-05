# AvalancheGo v1.15.3 + the Subnet-EVM plugin built from the same pinned go.mod.
# Build from the repo root: docker build -f deploy/fuji-node/Dockerfile .
FROM golang:1.27-bookworm AS plugin
WORKDIR /src
COPY go.mod go.sum ./
RUN go build -o /plugins/srEXiWaHuhNyGwPUi444Tu47ZEDwxTWrbQiuD7FmgSAQ6X7Dy github.com/ava-labs/avalanchego/graft/subnet-evm/plugin

# Keep this tag equal to the avalanchego version in go.mod (rpcchainvm protocol must match).
FROM avaplatform/avalanchego:v1.15.3
COPY --from=plugin /plugins /plugins
