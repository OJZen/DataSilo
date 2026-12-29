#include "pms5003t.h"

#include <string.h>

static const uint8_t header[] = {0x42, 0x4d, 0x00, PMS5003T_FRAME_SIZE - 4};

static uint16_t read_be16(const uint8_t *bytes)
{
    return ((uint16_t)bytes[0] << 8) | bytes[1];
}

static void resync(pms5003t_parser_t *parser)
{
    // Preserve a new header that started inside the corrupted frame.
    for (size_t offset = 1; offset < parser->used; ++offset) {
        size_t remaining = parser->used - offset;
        size_t prefix = remaining < sizeof(header) ? remaining : sizeof(header);
        if (memcmp(parser->frame + offset, header, prefix) == 0) {
            memmove(parser->frame, parser->frame + offset, remaining);
            parser->used = remaining;
            return;
        }
    }
    parser->used = 0;
}

bool pms5003t_push(pms5003t_parser_t *parser, uint8_t byte, pms5003t_sample_t *sample)
{
    uint8_t *frame = parser->frame;
    frame[parser->used++] = byte;
    if (parser->used <= sizeof(header) && byte != header[parser->used - 1]) {
        resync(parser);
        return false;
    }
    if (parser->used < PMS5003T_FRAME_SIZE) {
        return false;
    }

    uint16_t checksum = 0;
    for (size_t i = 0; i < PMS5003T_FRAME_SIZE - 2; ++i) {
        checksum += frame[i];
    }
    if (checksum != read_be16(frame + PMS5003T_FRAME_SIZE - 2)) {
        resync(parser);
        return false;
    }

    // Data words 4 to 6 are the atmospheric PM values. Words 11 and 12 are T/RH.
    *sample = (pms5003t_sample_t){
        .pm1 = read_be16(frame + 10),
        .pm25 = read_be16(frame + 12),
        .pm10 = read_be16(frame + 14),
        .temperature_tenths = (int16_t)read_be16(frame + 24),
        .humidity_tenths = read_be16(frame + 26),
        .error_code = frame[29],
    };
    parser->used = 0;
    return true;
}
