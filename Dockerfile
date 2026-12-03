# syntax=docker/dockerfile:1
# 镜像只在 GitHub Actions 中构建并推送到 GHCR，部署机只拉取（ADR-0003、ADR-0008）。

FROM golang:1.26-bookworm AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags="-s -w" -o /out/yao-hot ./cmd/yao-hot

FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=build /out/yao-hot /yao-hot

WORKDIR /var/lib/yao-hot
EXPOSE 8080

ENTRYPOINT ["/yao-hot"]
