FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd/inventory/ ./cmd/inventory/
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o /bin/inventory ./cmd/inventory

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
ARG SOURCE_REVISION=unknown
LABEL org.opencontainers.image.revision=$SOURCE_REVISION
COPY --from=build /bin/inventory /usr/local/bin/inventory
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/inventory"]
