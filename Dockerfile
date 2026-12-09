# askd, the reference server of Ask 1.0: one static binary on SQLite.
#
#   docker build -t askd .
#   docker run -p 8080:8080 -v askd:/data askd
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /askd ./cmd/askd \
 && mkdir /data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /askd /askd
COPY --from=build --chown=65532:65532 /data /data
VOLUME /data
EXPOSE 8080
ENV ASKD_DB=/data/askd.db ASKD_ADDR=:8080
ENTRYPOINT ["/askd"]
CMD ["serve"]
