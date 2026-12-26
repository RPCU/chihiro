# syntax=docker/dockerfile:1
# The browser terminal's image: the tools a user may run and the small program
# that runs them. No shell, no package manager, no other command.
# Build from the repository root: docker build -f terminal/Dockerfile .
FROM alpine:3.23 AS tools
RUN apk add --no-cache build-base bzip2 ca-certificates curl linux-headers perl
WORKDIR /work
RUN mkdir -p /out/bin /out/etc/ssl/certs && cp /etc/ssl/certs/ca-certificates.crt /out/etc/ssl/certs/

# renovate: datasource=docker depName=busybox
ARG BUSYBOX_VERSION=1.38.0
ARG BUSYBOX_SHA256=34f9ea6ff8636f2c9241153b9114eefa9e65674a45318ae1ef95bb5f31c53bb2
COPY terminal/busybox.config terminal/build-busybox.sh /work/
RUN curl -fsSL "https://busybox.net/downloads/busybox-${BUSYBOX_VERSION}.tar.bz2" -o busybox.tar.bz2 \
    && echo "${BUSYBOX_SHA256}  busybox.tar.bz2" | sha256sum -c - \
    && tar xjf busybox.tar.bz2 && cd "busybox-${BUSYBOX_VERSION}" \
    && /work/build-busybox.sh /work/busybox.config \
    && for name in $(sed 's|.*/||' busybox.links); do cp busybox "/out/bin/$name"; done

# Each tool is checked against the checksum its project publishes.
# renovate: datasource=github-releases depName=kubernetes/kubernetes
ARG KUBECTL_VERSION=v1.37.4
RUN base="https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/amd64" \
    && curl -fsSL "$base/kubectl" -o /out/bin/kubectl \
    && echo "$(curl -fsSL "$base/kubectl.sha256")  /out/bin/kubectl" | sha256sum -c -

# renovate: datasource=github-releases depName=nklmilojevic/sofka
ARG SOFKA_VERSION=v0.44.1
RUN base="https://github.com/nklmilojevic/sofka/releases/download/${SOFKA_VERSION}" \
    && file="sofka-${SOFKA_VERSION}-x86_64-unknown-linux-musl.tar.gz" \
    && curl -fsSLO "$base/$file" && curl -fsSL "$base/SHA256SUMS" | grep " $file\$" | sha256sum -c - \
    && tar xzf "$file" -C /out/bin sofka

# renovate: datasource=github-releases depName=fluxcd/flux2
ARG FLUX_VERSION=v2.10.2
RUN base="https://github.com/fluxcd/flux2/releases/download/${FLUX_VERSION}" \
    && file="flux_${FLUX_VERSION#v}_linux_amd64.tar.gz" \
    && curl -fsSLO "$base/$file" \
    && curl -fsSL "$base/flux_${FLUX_VERSION#v}_checksums.txt" | grep " $file\$" | sha256sum -c - \
    && tar xzf "$file" -C /out/bin flux

# sveltosctl and yq publish no simple checksum file: pinned here.
# renovate: datasource=github-releases depName=projectsveltos/sveltosctl
ARG SVELTOSCTL_VERSION=v1.19.0
ARG SVELTOSCTL_SHA256=9f2247cb7ede16a339aff37acd325bd837d8a31af5b946bcc6b522830f673a38
RUN curl -fsSL "https://github.com/projectsveltos/sveltosctl/releases/download/${SVELTOSCTL_VERSION}/sveltosctl-linux-amd64" -o /out/bin/sveltosctl \
    && echo "${SVELTOSCTL_SHA256}  /out/bin/sveltosctl" | sha256sum -c -

# renovate: datasource=github-releases depName=mikefarah/yq
ARG YQ_VERSION=v4.55.1
ARG YQ_SHA256=6e92be74575f4a03255b0aff9f7fcba37071a26c955387d4f62ca21ed4e190e9
RUN curl -fsSL "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_amd64" -o /out/bin/yq \
    && echo "${YQ_SHA256}  /out/bin/yq" | sha256sum -c -

# renovate: datasource=github-releases depName=jqlang/jq extractVersion=^jq-(?<version>.+)$
ARG JQ_VERSION=1.8.2
RUN base="https://github.com/jqlang/jq/releases/download/jq-${JQ_VERSION}" \
    && curl -fsSLO "$base/jq-linux-amd64" \
    && curl -fsSL "$base/sha256sum.txt" | grep ' jq-linux-amd64$' | sha256sum -c - \
    && mv jq-linux-amd64 /out/bin/jq

RUN chmod 0755 /out/bin/*

FROM golang:1.26 AS launcher
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY internal/terminal/handshake internal/terminal/handshake
COPY terminal terminal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o /out/terminal ./terminal

FROM scratch
COPY --from=tools /out/ /
COPY --from=launcher /out/terminal /bin/terminal
USER 65532:65532
ENTRYPOINT ["/bin/terminal", "hold"]
