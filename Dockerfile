# HTTP mode image (see README, "Remote (HTTP) mode"). Stdio users don't need it.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY *.go ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /telegram-bot-mcp .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /telegram-bot-mcp /telegram-bot-mcp
USER nonroot:nonroot
EXPOSE 8093
ENTRYPOINT ["/telegram-bot-mcp"]
CMD ["-http", ":8093"]
