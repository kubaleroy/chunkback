FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
# The final image has no time zone files, so they go into the binary (set TZ to use them).
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -tags timetzdata -ldflags "-s -w -X main.version=$VERSION" -o /out/chunkback . \
 && mkdir /out/repo

FROM scratch
COPY --from=build /out/chunkback /usr/local/bin/chunkback
COPY --from=build --chown=1000:1000 /out/repo /repo
ENV CHUNKBACK_WORLD=/data/world CHUNKBACK_REPO=/repo CHUNKBACK_LISTEN=0.0.0.0:8427
# Has to be the user that owns the world. itzg/minecraft-server uses 1000.
USER 1000:1000
EXPOSE 8427
ENTRYPOINT ["chunkback"]
CMD ["run"]
