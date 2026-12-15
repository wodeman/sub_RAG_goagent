ARG GO_IMAGE=golang:1.27.4-alpine
FROM ${GO_IMAGE} AS build
WORKDIR /src
ARG GOPROXY=https://proxy.golang.org,direct
ENV CGO_ENABLED=0 GOPROXY=${GOPROXY}
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN go build -trimpath -o /out/sub_RAG_goagent ./cmd/server

FROM alpine:3.23
WORKDIR /app
COPY --from=build /out/sub_RAG_goagent /app/sub_RAG_goagent
COPY config.example.yaml /app/config.yaml
ENV HEX_WORKSPACE_LISTEN=0.0.0.0:8098
EXPOSE 8098
USER 65532:65532
ENTRYPOINT ["/app/sub_RAG_goagent"]
