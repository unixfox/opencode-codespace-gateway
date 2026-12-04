# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG TARGETOS TARGETARCH VERSION=dev
ENV CGO_ENABLED=0
RUN LDFLAGS="-s -w -X main.version=${VERSION}" \
 && GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "$LDFLAGS" -o /out/ocgw . \
 && GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS" -o /out/agents/ocgw-linux-amd64 . \
 && GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o /out/agents/ocgw-linux-arm64 .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/ocgw /ocgw
# The gateway serves these to the codespace (/_ocgw/agent/linux-<arch>).
COPY --from=build /out/agents /opt/ocgw/agents
EXPOSE 8080
ENTRYPOINT ["/ocgw"]
CMD ["gateway"]
