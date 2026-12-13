# Static runtime image for the Go bot.
#
# The bot is a single static binary with no CGO and no runtime dependencies, so
# the final stage is a distroless static image: CA certificates for outbound
# provider TLS, nothing else. The bundle is mounted at runtime and is not part of
# the image; set BOT_BUNDLE_PATH (and LLM_* variables) when running it.
#
#   make docker
#   docker run --rm -p 8080:8080 \
#     -v "$PWD/build/bundle.reab:/bundle.reab:ro" \
#     -e BOT_BUNDLE_PATH=/bundle.reab \
#     -e BOT_LLM_PROVIDER=mock \
#     rea-chatbot:dev

FROM golang:1.22-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOOS=linux
COPY bot/ ./bot/
RUN cd bot \
    && go build -trimpath -ldflags "-s -w" -o /out/chatbot ./cmd/bot

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/chatbot /chatbot
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/chatbot"]
