# --- Stage 1: build rlottie + tgs2raw ---
FROM debian:bookworm-slim AS rlottie-builder
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential cmake ninja-build git ca-certificates zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src
RUN git clone --depth 1 https://github.com/Samsung/rlottie.git rlottie \
    && cmake -S rlottie -B rlottie/build -G Ninja \
       -DCMAKE_BUILD_TYPE=Release \
       -DCMAKE_CXX_FLAGS="-include cstdint" \
       -DBUILD_SHARED_LIBS=OFF \
       -DLOTTIE_MODULE=OFF \
       -DLOTTIE_THREAD=OFF \
    && cmake --build rlottie/build

COPY tools/tgs2raw/main.cpp /src/tgs2raw.cpp
RUN g++ -O3 -std=c++17 /src/tgs2raw.cpp \
    -I/src/rlottie/inc \
    /src/rlottie/build/librlottie.a \
    -lz -lpthread \
    -o /usr/local/bin/tgs2raw \
    && strip /usr/local/bin/tgs2raw

# --- Stage 2: build Go bot binary ---
FROM golang:1.23-bookworm AS go-builder
WORKDIR /app
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /usr/local/bin/telestbot1 ./cmd/bot

# --- Stage 3: minimal runtime image ---
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates ffmpeg zlib1g libstdc++6 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd -r -u 10001 -s /usr/sbin/nologin botuser \
    && install -d -m 755 -o botuser -g botuser /var/cache/telestbot1

COPY --from=rlottie-builder /usr/local/bin/tgs2raw /usr/local/bin/tgs2raw
COPY --from=go-builder /usr/local/bin/telestbot1 /usr/local/bin/telestbot1

ENV TMPDIR=/var/cache/telestbot1
USER botuser
WORKDIR /var/cache/telestbot1
ENTRYPOINT ["/usr/local/bin/telestbot1"]
