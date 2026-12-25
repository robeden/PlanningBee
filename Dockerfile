# syntax=docker/dockerfile:1

# Build on the host's native platform and cross-compile, so multi-arch builds
# don't need emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/planningbee ./cmd/planningbee
# Writable directory for the ecobee token, owned by the distroless "nonroot" user.
RUN mkdir -p /out/data && chown 65532:65532 /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/planningbee /planningbee
COPY --from=build --chown=65532:65532 /out/data /data
# The rooms file is built in; deploying again picks up changes to it.
COPY deploy/planningbee.yaml /config/planningbee.yaml
ENV PLANNINGBEE_ROOMS=/config/planningbee.yaml \
    PLANNINGBEE_TOKEN_FILE=/data/ecobee-token.json
VOLUME /data
ENTRYPOINT ["/planningbee"]
