# HTTP mode image (see README, "Remote (HTTP) mode"). Stdio users don't need it.
FROM golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY *.go icon.svg ./
COPY scripts/notices.sh scripts/
RUN scripts/notices.sh > /THIRD_PARTY_NOTICES.txt
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /telegram-bot-mcp .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /telegram-bot-mcp /telegram-bot-mcp
COPY --from=build /THIRD_PARTY_NOTICES.txt /
COPY LICENSE /
USER nonroot:nonroot
EXPOSE 8093
ENTRYPOINT ["/telegram-bot-mcp"]
# All interfaces inside the container: publish it on loopback only (-p 127.0.0.1:8093:8093),
# and with host networking pass -http 127.0.0.1:8093 instead.
CMD ["-http", ":8093"]
