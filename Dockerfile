# One Dockerfile for every service: docker build --build-arg SERVICE=dw -t webproxy-dw .
# SERVICE is one of: dw, proxy, source, client.

FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG SERVICE=dw
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${SERVICE}

# distroless: no shell, no package manager, runs as an unprivileged user.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/app /app/app
# The data-source node reads its employee file from here and writes changes back.
COPY --chown=nonroot:nonroot data /app/data
USER nonroot:nonroot
ENTRYPOINT ["/app/app"]
