FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/payflow .

FROM alpine:3.20
RUN adduser -D -u 10001 payflow && apk add --no-cache ca-certificates
COPY --from=build /out/payflow /usr/local/bin/payflow
USER payflow
EXPOSE 8080
ENTRYPOINT ["payflow"]
