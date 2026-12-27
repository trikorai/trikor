# syntax=docker/dockerfile:1
# trikor container image: the trikor binary plus the CLIs it shells out to (git, helm,
# kubectl for `kubectl kustomize`). Multi-arch via buildx (linux/amd64, linux/arm64).
#   docker buildx build --platform linux/amd64,linux/arm64 -t ghcr.io/trikorai/trikor:dev .

ARG GO_VERSION=1.27.5
ARG ALPINE_VERSION=3.24

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev COMMIT=none DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
      -o /out/trikor ./cmd/trikor

# Pinned tool versions, each verified against its upstream SHA-256.
FROM alpine:${ALPINE_VERSION} AS tools
ARG TARGETARCH
ARG KUBECTL_VERSION=v1.38.0
ARG HELM_VERSION=v3.22.2
RUN apk add --no-cache curl
RUN set -eu; \
    url="https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl"; \
    curl -fsSLo /kubectl "$url"; \
    echo "$(curl -fsSL "$url.sha256")  /kubectl" | sha256sum -c -; \
    chmod 0755 /kubectl
RUN set -eu; \
    url="https://get.helm.sh/helm-${HELM_VERSION}-linux-${TARGETARCH}.tar.gz"; \
    curl -fsSLo /helm.tgz "$url"; \
    echo "$(curl -fsSL "$url.sha256sum" | cut -d' ' -f1)  /helm.tgz" | sha256sum -c -; \
    tar -xzf /helm.tgz -C /tmp "linux-${TARGETARCH}/helm"; \
    install -m 0755 "/tmp/linux-${TARGETARCH}/helm" /helm

FROM alpine:${ALPINE_VERSION}
LABEL org.opencontainers.image.title="trikor" \
      org.opencontainers.image.description="GitOps-native Kubernetes rightsizing: read-only scan, PRs to the file that owns each workload" \
      org.opencontainers.image.source="https://github.com/trikorai/trikor" \
      org.opencontainers.image.licenses="Apache-2.0"
# apk upgrade: take the fixed revisions of the base packages (busybox, OpenSSL) at build time,
# not only the ones in the base image's release.
RUN apk upgrade --no-cache && apk add --no-cache git ca-certificates
COPY --from=tools /kubectl /usr/local/bin/kubectl
COPY --from=tools /helm /usr/local/bin/helm
COPY --from=build /out/trikor /usr/local/bin/trikor
# Non-root. git and helm need a writable HOME; with readOnlyRootFilesystem, mount an emptyDir at /tmp.
USER 65532:65532
ENV HOME=/tmp
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/trikor"]
CMD ["--help"]
