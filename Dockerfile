# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web
COPY examples ./examples
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/stablepay ./cmd/stablepay \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/webhook-receiver ./examples/webhook-receiver

# No shell, no package manager, runs as a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ /
EXPOSE 8080
ENTRYPOINT ["/stablepay"]
CMD ["api"]
