#include "epaper_view.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "esp_app_desc.h"
#include "esp_timer.h"
#include "mbedtls/platform_util.h"

#include "epaper_demo.h"
#include "epaper_demo_labels.h"
#include "event_log.h"
#include "gateway_console.h"
#include "lan_identity.h"
#include "network.h"
#include "third_party/qrcodegen/qrcodegen.h"

enum { FILLED_BLACK, FILLED_RED };
enum { TREND_BINS = 12, BIN_SECONDS = 300, QR_MAX_VERSION = 9 };

static void pixel(uint8_t *frame, int x, int y, int ink)
{
    if ((unsigned)x >= EPAPER_WIDTH || (unsigned)y >= EPAPER_HEIGHT) {
        return;
    }
    const size_t index = y * (EPAPER_WIDTH / 8) + x / 8;
    const uint8_t bit = 0x80 >> (x % 8);
    if (ink == FILLED_RED) {
        frame[EPAPER_PLANE_BYTES + index] |= bit;
        frame[index] |= bit;
    } else {
        frame[index] &= ~bit;
        frame[EPAPER_PLANE_BYTES + index] &= ~bit;
    }
}

static void rect(uint8_t *frame, int x, int y, int width, int height)
{
    for (int dy = 0; dy < height; ++dy) {
        for (int dx = 0; dx < width; ++dx) {
            pixel(frame, x + dx, y + dy, FILLED_BLACK);
        }
    }
}

static void line(uint8_t *frame, int x0, int y0, int x1, int y1)
{
    int steps = abs(x1 - x0);
    if (abs(y1 - y0) > steps) {
        steps = abs(y1 - y0);
    }
    if (steps == 0) {
        rect(frame, x0, y0, 3, 3);
        return;
    }
    for (int i = 0; i <= steps; ++i) {
        rect(frame, x0 + (x1 - x0) * i / steps, y0 + (y1 - y0) * i / steps, 3, 3);
    }
}

static void label(uint8_t *frame, int x, int y, const epaper_label_t *text, int ink)
{
    int stride = (text->width + 7) / 8;
    for (int row = 0; row < text->height; ++row) {
        for (int col = 0; col < text->width; ++col) {
            if (text->pixels[row * stride + col / 8] & (0x80 >> (col % 8))) {
                pixel(frame, x + col, y + row, ink);
            }
        }
    }
}

static void centered(uint8_t *frame, int y, const epaper_label_t *text, int ink)
{
    label(frame, (EPAPER_WIDTH - text->width) / 2, y, text, ink);
}

static const epaper_glyph_t *glyph(const epaper_font_t *font, char ch)
{
    const char *match = strchr(font->characters, ch);
    if (match == NULL) {
        match = strchr(font->characters, '?');
    }
    return match == NULL ? NULL : &font->glyphs[match - font->characters];
}

static int measure(const epaper_font_t *font, const char *text)
{
    int width = 0;
    while (*text) {
        const epaper_glyph_t *ch = glyph(font, *text++);
        width += ch ? ch->advance : 0;
    }
    return width;
}

static int ascii(uint8_t *frame, int x, int baseline, const epaper_font_t *font, const char *text)
{
    while (*text) {
        const epaper_glyph_t *ch = glyph(font, *text++);
        if (ch != NULL) {
            label(frame, x + ch->x, baseline + ch->y, &ch->image, FILLED_BLACK);
            x += ch->advance;
        }
    }
    return x;
}

static void format_hm(char output[6], uint32_t utc)
{
    // The display uses China Standard Time. Sample timestamps remain UTC.
    time_t local = (time_t)utc + 8 * 3600;
    struct tm parts;
    gmtime_r(&local, &parts);
    strftime(output, 6, "%H:%M", &parts);
}

static void header(uint8_t *frame, const epaper_label_t *title, const epaper_label_t *status)
{
    label(frame, 26, 22, title, FILLED_BLACK);
    label(frame, 374 - status->width, 26, status, FILLED_BLACK);
    rect(frame, 26, 53, 348, 2);
}

static const epaper_label_t *wifi_status(void)
{
    return collector_network_has_ip() ? &label_online : &label_offline;
}

static void reading_footer(uint8_t *frame, const live_reading_t *live, const epaper_label_t *page_name)
{
    label(frame, 374 - page_name->width, 273, page_name, FILLED_BLACK);
    const char *state = gateway_sensor_name();
    bool error = !strcmp(state, "error") || !strcmp(state, "offline");
    if (!live->sample_at) {
        const epaper_label_t *hint = !strcmp(state, "warming_up") ? &label_warming :
                                     error ? &label_sensor_error : &label_waiting;
        label(frame, 26, 273, hint, error ? FILLED_RED : FILLED_BLACK);
        return;
    }
    const bool stale = strcmp(state, "online") != 0;
    const epaper_label_t *prefix = stale ? &label_last_sample : &label_sampled;
    char time[16];
    label(frame, 26, 273, prefix, stale && error ? FILLED_RED : FILLED_BLACK);
    int x = 26 + prefix->width + 8;
    if (live->sample.utc) {
        format_hm(time, live->sample.utc);
        ascii(frame, x, 289, &font_small, time);
    } else {
        label(frame, x, 273, &label_uptime, FILLED_BLACK);
        snprintf(time, sizeof(time), "%lu", (unsigned long)(live->sample.uptime / 60));
        x = ascii(frame, x + label_uptime.width + 4, 289, &font_small, time);
        label(frame, x + 3, 273, &label_minutes, FILLED_BLACK);
    }
}

static void right_text(uint8_t *frame, int right, int baseline, const epaper_font_t *font, const char *text)
{
    ascii(frame, right - measure(font, text), baseline, font, text);
}

static void secondary_reading(uint8_t *frame, int y, const epaper_label_t *name,
                              uint16_t value, bool available)
{
    label(frame, 237, y, name, FILLED_BLACK);
    char number[8] = "-";
    if (available) {
        snprintf(number, sizeof(number), "%u", (unsigned)value);
    }
    ascii(frame, 237, y + 51, &font_reading, number);
}

static void tenths(uint8_t *frame, int x, int baseline, int value, const epaper_label_t *unit)
{
    char number[16];
    int magnitude = abs(value);
    snprintf(number, sizeof(number), "%s%d.%d", value < 0 ? "-" : "", magnitude / 10, magnitude % 10);
    int unit_x = ascii(frame, x, baseline, &font_reading, number);
    label(frame, unit_x + 6, baseline - unit->height, unit, FILLED_BLACK);
}

static void overview(uint8_t *frame, const live_reading_t *live)
{
    header(frame, &label_brand, wifi_status());
    const bool available = live->sample_at != 0;
    const pms5003t_sample_t *sample = &live->sample.values;
    char number[8] = "-";
    if (available) {
        snprintf(number, sizeof(number), "%u", (unsigned)sample->pm25);
    }
    label(frame, 26, 65, &label_pm25, FILLED_RED);
    const epaper_font_t *font = measure(&font_main, number) <= 197 ? &font_main : &font_compact;
    ascii(frame, 22, 165, font, number);
    label(frame, 26, 172, &label_mass, FILLED_BLACK);
    secondary_reading(frame, 66, &label_pm1, sample->pm1, available);
    secondary_reading(frame, 132, &label_pm10, sample->pm10, available);
    rect(frame, 26, 201, 348, 2);
    label(frame, 26, 212, &label_temperature, FILLED_BLACK);
    label(frame, 237, 212, &label_humidity, FILLED_BLACK);
    if (available) {
        tenths(frame, 26, 261, sample->temperature_tenths, &label_degree);
        tenths(frame, 237, 261, sample->humidity_tenths, &label_percent);
    } else {
        ascii(frame, 26, 261, &font_reading, "-");
        ascii(frame, 237, 261, &font_reading, "-");
    }
    reading_footer(frame, live, &label_overview);
}

static void large_reading(uint8_t *frame, const live_reading_t *live)
{
    header(frame, &label_brand, wifi_status());
    centered(frame, 65, &label_pm25, FILLED_RED);
    char number[8] = "-";
    if (live->sample_at) {
        snprintf(number, sizeof(number), "%u", (unsigned)live->sample.values.pm25);
    }
    const epaper_font_t *font = measure(&font_large, number) <= 348 ? &font_large : &font_main;
    ascii(frame, (EPAPER_WIDTH - measure(font, number)) / 2, 212, font, number);
    centered(frame, 226, &label_mass, FILLED_BLACK);
    reading_footer(frame, live, &label_large);
}

typedef struct { uint32_t sum, count; } trend_bin_t;

static void read_trend(trend_bin_t bins[TREND_BINS], uint32_t end_utc, uint32_t end_uptime)
{
    // At the 2-second sample cadence, 12 full sectors cover about 100 minutes.
    uint64_t cursor = sample_log_recent_cursor(12);
    uint32_t boot = event_log_boot();
    for (;;) {
        logged_sample_t samples[32];
        uint64_t next;
        size_t count;
        if (sample_log_read(cursor, samples, 32, &next, &count) != ESP_OK || next == cursor) {
            return;
        }
        cursor = next;
        for (size_t i = 0; i < count; ++i) {
            const logged_sample_t *sample = &samples[i];
            uint32_t age;
            if (end_utc && sample->utc && sample->utc <= end_utc) {
                age = end_utc - sample->utc;
            } else if (sample->boot == boot && sample->uptime <= end_uptime) {
                age = end_uptime - sample->uptime;
            } else {
                continue;
            }
            if (age < TREND_BINS * BIN_SECONDS) {
                trend_bin_t *bin = &bins[TREND_BINS - 1 - age / BIN_SECONDS];
                bin->sum += sample->values.pm25;
                ++bin->count;
            }
        }
    }
}

static void trend(uint8_t *frame, const live_reading_t *live)
{
    header(frame, &label_brand, wifi_status());
    label(frame, 26, 68, &label_pm25, FILLED_RED);
    char reading[8] = "-";
    if (live->sample_at) {
        snprintf(reading, sizeof(reading), "%u", (unsigned)live->sample.values.pm25);
    }
    int unit_x = ascii(frame, 26 + label_pm25.width + 12, 91, &font_reading, reading);
    label(frame, unit_x + 8, 91 - label_mass.height, &label_mass, FILLED_BLACK);
    label(frame, 374 - label_hour.width, 105, &label_hour, FILLED_BLACK);
    const uint32_t now = collector_utc_seconds();
    const uint32_t uptime = (uint32_t)(esp_timer_get_time() / INT64_C(1000000));
    trend_bin_t bins[TREND_BINS] = {0};
    read_trend(bins, now, uptime);
    unsigned high = 30;
    bool any = false;
    for (int i = 0; i < TREND_BINS; ++i) {
        if (bins[i].count) {
            unsigned value = bins[i].sum / bins[i].count;
            if (value > high) {
                high = ((value + 9) / 10) * 10;
            }
            any = true;
        }
    }
    if (!any) {
        centered(frame, 163, &label_no_sample, FILLED_BLACK);
        reading_footer(frame, live, &label_trend);
        return;
    }

    const int plot_left = 71, plot_right = 368;
    const int plot_top = 135, plot_bottom = 224;
    rect(frame, plot_left, plot_bottom, plot_right - plot_left + 1, 1);
    for (int tick = 0; tick <= 2; ++tick) {
        const int y = plot_bottom - (plot_bottom - plot_top) * tick / 2;
        char number[12];
        snprintf(number, sizeof(number), "%u", high * tick / 2);
        right_text(frame, 57, y + 6, &font_small, number);
    }
    int last_x = -1;
    int last_y = 0;
    int newest_x = 0;
    int newest_y = 0;
    for (int i = 0; i < TREND_BINS; ++i) {
        if (bins[i].count == 0) {
            last_x = -1;
            continue;
        }
        int x = plot_left + (plot_right - plot_left) * i / (TREND_BINS - 1);
        int y = plot_bottom - (int)((plot_bottom - plot_top) * (bins[i].sum / bins[i].count) / high);
        if (last_x >= 0) {
            line(frame, last_x, last_y, x, y);
        }
        rect(frame, x - 1, y - 1, 3, 3);
        last_x = x;
        last_y = y;
        newest_x = x;
        newest_y = y;
    }
    for (int dy = -4; dy <= 4; ++dy) {
        for (int dx = -4; dx <= 4; ++dx) {
            if (dx * dx + dy * dy <= 16) {
                pixel(frame, newest_x + dx, newest_y + dy, FILLED_RED);
            }
        }
    }
    for (int i = 0; i < 3; ++i) {
        unsigned minutes = 60 - 30 * i;
        char time[8];
        if (now > minutes * 60) {
            format_hm(time, now - minutes * 60);
        } else {
            snprintf(time, sizeof(time), "%u", minutes);
        }
        int x = plot_left + (plot_right - plot_left - measure(&font_small, time)) * i / 2;
        if (!now && i == 2) {
            x -= label_minutes_ago.width + 6;
        }
        ascii(frame, x, 251, &font_small, time);
    }
    if (!now) {
        label(frame, plot_right - label_minutes_ago.width, 237, &label_minutes_ago, FILLED_BLACK);
    }
    reading_footer(frame, live, &label_trend);
}

static bool qr(uint8_t *frame, const char *payload)
{
    uint8_t scratch[qrcodegen_BUFFER_LEN_FOR_VERSION(QR_MAX_VERSION)];
    uint8_t bitmap[qrcodegen_BUFFER_LEN_FOR_VERSION(QR_MAX_VERSION)];
    bool valid = qrcodegen_encodeText(payload, scratch, bitmap, qrcodegen_Ecc_MEDIUM,
                                    qrcodegen_VERSION_MIN, QR_MAX_VERSION, qrcodegen_Mask_AUTO, true);
    if (valid) {
        int size = qrcodegen_getSize(bitmap);
        int scale = 183 / (size + 8);
        int offset_x = 16 + (183 - size * scale) / 2;
        int offset_y = 64 + (183 - size * scale) / 2;
        for (int y = 0; y < size; ++y) {
            for (int x = 0; x < size; ++x) {
                if (qrcodegen_getModule(bitmap, x, y)) {
                    rect(frame, offset_x + x * scale, offset_y + y * scale, scale, scale);
                }
            }
        }
    }
    mbedtls_platform_zeroize(scratch, sizeof(scratch));
    mbedtls_platform_zeroize(bitmap, sizeof(bitmap));
    return valid;
}

static void device(uint8_t *frame)
{
    header(frame, &label_device, wifi_status());
    const char *id = lan_device_id();
    char payload[80];
    char address[16] = "-";
    int rssi = 0;
    collector_network_status(address, sizeof(address), &rssi);
    if (id && *id) {
        snprintf(payload, sizeof(payload), "datasilo://device/%s", id);
        qr(frame, payload);
    } else {
        label(frame, 35, 146, &label_qr_unavailable, FILLED_BLACK);
    }
    const char *device_id = id && *id ? id : "-";
    const epaper_font_t *id_font = measure(&font_detail, device_id) <= 157 ? &font_detail : &font_small;
    const epaper_font_t *ip_font = measure(&font_detail, address) <= 157 ? &font_detail : &font_small;
    label(frame, 216, 74, &label_device_id, FILLED_BLACK);
    ascii(frame, 216, 112, id_font, device_id);
    label(frame, 216, 130, &label_ip, FILLED_BLACK);
    ascii(frame, 216, 168, ip_font, address);
    label(frame, 216, 186, &label_version, FILLED_BLACK);
    char version[17];
    snprintf(version, sizeof(version), "%.16s", esp_app_get_description()->version);
    ascii(frame, 216, 224, &font_detail, version);
    label(frame, 26, 273, &label_return_page, FILLED_BLACK);
    label(frame, 374 - label_start_setup.width, 273, &label_start_setup, FILLED_BLACK);
}

static void setup_page(uint8_t *frame)
{
    header(frame, &label_setup, &label_bluetooth);
    label(frame, 26, 273, &label_cancel, FILLED_BLACK);
    char payload[COLLECTOR_SETUP_QR_CAPACITY] = {0};
    bool active = collector_network_setup_qr(payload, sizeof(payload)) && qr(frame, payload);
    mbedtls_platform_zeroize(payload, sizeof(payload));
    if (active) {
        label(frame, 216, 77, &label_open_app, FILLED_BLACK);
        label(frame, 216, 109, &label_scan, FILLED_BLACK);
        label(frame, 216, 156, &label_choose_wifi, FILLED_BLACK);
        label(frame, 216, 193, &label_setup_window, FILLED_BLACK);
        label(frame, 374 - label_scanning.width, 273, &label_scanning, FILLED_BLACK);
        return;
    }
    const bool failed = collector_network_setup_state() == COLLECTOR_SETUP_FAILED;
    bool saved = collector_network_setup_state() == COLLECTOR_SETUP_SAVED;
    centered(frame, 114, saved ? &label_saved : failed ? &label_failed : &label_ended,
             failed ? FILLED_RED : FILLED_BLACK);
    centered(frame, 165, &label_retry, FILLED_BLACK);
}

void epaper_draw_page(uint8_t *frame, epaper_page_t page)
{
    memset(frame, 0xFF, EPAPER_PLANE_BYTES);
    memset(frame + EPAPER_PLANE_BYTES, 0, EPAPER_PLANE_BYTES);
    live_reading_t live;
    gateway_live_reading(&live);
    switch (page) {
    case EPAPER_OVERVIEW: overview(frame, &live); break;
    case EPAPER_LARGE: large_reading(frame, &live); break;
    case EPAPER_TREND: trend(frame, &live); break;
    case EPAPER_DEVICE: device(frame); break;
    case EPAPER_SETUP: setup_page(frame); break;
    case EPAPER_START_SETUP: break;
    }
}
