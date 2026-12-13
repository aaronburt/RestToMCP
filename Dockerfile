FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /resttomcp ./cmd/resttomcp

FROM gcr.io/distroless/static:nonroot
COPY --from=build /resttomcp /resttomcp
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/resttomcp", "serve", "--config", "/config/tools.yaml", "--listen", "0.0.0.0:8080"]
