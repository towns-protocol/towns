# Build context: /home/chimpfone/towns/repos/towns/core
FROM golang:1.25.5-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/registry-rpc ./cmd/registry_rpc

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/registry-rpc /usr/local/bin/registry-rpc
EXPOSE 8545 8546
ENTRYPOINT ["/usr/local/bin/registry-rpc"]
CMD ["serve"]
