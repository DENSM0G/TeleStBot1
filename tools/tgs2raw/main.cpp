#include <algorithm>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <iostream>
#include <string>
#include <vector>
#include <zlib.h>
#include <rlottie.h>

static bool readGzipFile(const char* path, std::string& out) {
    gzFile gz = gzopen(path, "rb");
    if (!gz) {
        return false;
    }
    char buf[16384];
    int n = 0;
    while ((n = gzread(gz, buf, sizeof(buf))) > 0) {
        out.append(buf, static_cast<size_t>(n));
    }
    int errnum = 0;
    gzerror(gz, &errnum);
    gzclose(gz);
    return errnum == Z_OK || errnum == Z_STREAM_END;
}

int main(int argc, char** argv) {
    if (argc != 5) {
        std::cerr << "usage: tgs2raw <input.tgs> <output.rgba> <size> <target_fps>\n";
        return 2;
    }

    const char* inPath = argv[1];
    const char* outPath = argv[2];
    const int size = std::atoi(argv[3]);
    const double targetFps = std::atof(argv[4]);

    if (size <= 0 || size > 4096) {
        std::cerr << "invalid render size\n";
        return 2;
    }

    std::string jsonData;
    if (!readGzipFile(inPath, jsonData) || jsonData.empty()) {
        std::cerr << "failed to read or decompress tgs file\n";
        return 1;
    }

    auto anim = rlottie::Animation::loadFromData(jsonData, inPath, "", false);
    if (!anim) {
        std::cerr << "rlottie failed to parse animation\n";
        return 1;
    }

    const size_t totalFrames = anim->totalFrame();
    if (totalFrames == 0) {
        std::cerr << "animation contains 0 frames\n";
        return 1;
    }

    double nativeFps = anim->frameRate();
    if (nativeFps <= 0.0) {
        nativeFps = 60.0;
    }
    double duration = anim->duration();
    if (duration <= 0.0) {
        duration = static_cast<double>(totalFrames) / nativeFps;
    }

    const bool useNative = (targetFps <= 0.0 || std::fabs(targetFps - nativeFps) < 0.05);
    const size_t outCount = useNative
        ? totalFrames
        : static_cast<size_t>(std::max<long long>(1, std::llround(duration * targetFps)));

    std::ofstream out(outPath, std::ios::binary | std::ios::trunc);
    if (!out) {
        std::cerr << "failed to open output file\n";
        return 1;
    }

    const size_t pixels = static_cast<size_t>(size) * static_cast<size_t>(size);
    std::vector<uint32_t> argb(pixels);
    std::vector<uint8_t> rgba(pixels * 4);

    for (size_t i = 0; i < outCount; ++i) {
        size_t srcFrame = i;
        if (!useNative) {
            double pos = (outCount > 1)
                ? (static_cast<double>(i) / static_cast<double>(outCount))
                : 0.0;
            srcFrame = anim->frameAtPos(pos);
            if (srcFrame >= totalFrames) {
                srcFrame = totalFrames - 1;
            }
        }

        std::fill(argb.begin(), argb.end(), 0u);
        rlottie::Surface surface(argb.data(), size, size, static_cast<size_t>(size) * 4);
        anim->renderSync(srcFrame, surface, true);

        // Convert premultiplied ARGB32 -> straight RGBA8888 to avoid dark halos
        for (size_t p = 0; p < pixels; ++p) {
            const uint32_t px = argb[p];
            const uint32_t a = (px >> 24) & 0xFFu;
            uint32_t r = (px >> 16) & 0xFFu;
            uint32_t g = (px >> 8) & 0xFFu;
            uint32_t b = px & 0xFFu;

            if (a == 0) {
                r = g = b = 0;
            } else if (a < 255) {
                r = std::min<uint32_t>(255u, (r * 255u + a / 2u) / a);
                g = std::min<uint32_t>(255u, (g * 255u + a / 2u) / a);
                b = std::min<uint32_t>(255u, (b * 255u + a / 2u) / a);
            }

            const size_t idx = p * 4;
            rgba[idx + 0] = static_cast<uint8_t>(r);
            rgba[idx + 1] = static_cast<uint8_t>(g);
            rgba[idx + 2] = static_cast<uint8_t>(b);
            rgba[idx + 3] = static_cast<uint8_t>(a);
        }

        out.write(reinterpret_cast<const char*>(rgba.data()), static_cast<std::streamsize>(rgba.size()));
        if (!out) {
            std::cerr << "failed while writing frame data\n";
            return 1;
        }
    }

    out.flush();
    std::cout << outCount << "\n";
    return 0;
}
