# syntax=docker/dockerfile:1
FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dispatchd ./cmd/dispatchd

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/dispatchd /dispatchd
COPY configs /configs
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/dispatchd", "-addr", ":8080", "-configs", "/configs"]
