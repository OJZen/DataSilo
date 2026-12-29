#include "gateway_console.h"

#include <inttypes.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"

#include "event_log.h"
#include "lan_identity.h"
#include "network.h"

#define CONTROL "COLLECTOR_CTL "
#define HEARTBEAT_US INT64_C(5000000)
#define RECENT_EVENTS 64
#define HISTORY_BATCH 24
#define SAMPLE_FIELDS "%" PRIu64 " %" PRIu32 " %" PRIu32 " %" PRIu32 " %u %u %u %d %u"
#define SAMPLE_ARGS(s) (s)->id, (s)->boot, (s)->uptime, (s)->utc, \
                       (unsigned)(s)->values.pm1, (unsigned)(s)->values.pm25, \
                       (unsigned)(s)->values.pm10, (int)(s)->values.temperature_tenths, \
                       (unsigned)(s)->values.humidity_tenths

static logged_sample_t history[HISTORY_BATCH];

static atomic_int current_sensor;
static portMUX_TYPE pms_frame_lock = portMUX_INITIALIZER_UNLOCKED;
static live_reading_t reading;

void gateway_console_sensor(sensor_status_t status)
{
    atomic_store(&current_sensor, status);
}

void gateway_console_pms_frame(const uint8_t frame[PMS5003T_FRAME_SIZE])
{
    int64_t now = esp_timer_get_time();
    portENTER_CRITICAL(&pms_frame_lock);
    memcpy(reading.frame, frame, sizeof(reading.frame));
    reading.frame_at = now;
    portEXIT_CRITICAL(&pms_frame_lock);
}

static void send_pms_frame(void)
{
    const char digits[] = "0123456789abcdef";
    live_reading_t current;
    gateway_live_reading(&current);
    int64_t received = current.frame_at;
    if (!received || esp_timer_get_time() - received > INT64_C(10000000)) {
        puts(CONTROL "PMS NONE");
        return;
    }
    char hex[2 * sizeof(current.frame) + 1];
    for (size_t i = 0; i < sizeof(current.frame); ++i) {
        hex[i * 2] = digits[current.frame[i] >> 4];
        hex[i * 2 + 1] = digits[current.frame[i] & 0xf];
    }
    hex[sizeof(hex) - 1] = '\0';
    printf(CONTROL "PMS %" PRId64 " %s\n", received / 1000, hex);
}

const char *gateway_sensor_name(void)
{
    const char *const names[] = {"waiting", "warming_up", "online", "offline", "error", "stale"};
    return names[atomic_load(&current_sensor)];
}

void gateway_live_reading(live_reading_t *out)
{
    portENTER_CRITICAL(&pms_frame_lock);
    *out = reading;
    portEXIT_CRITICAL(&pms_frame_lock);
}

static void heartbeat(void)
{
    char address[16] = "-";
    int rssi = 0;
    collector_network_status(address, sizeof(address), &rssi);
    printf(CONTROL "HISTORY 1\n" CONTROL "READY 1 %" PRIu32 " %d %s %s\n", event_log_boot(), rssi, address,
           gateway_sensor_name());
}

void gateway_console_sample(const logged_sample_t *sample)
{
    int64_t now = esp_timer_get_time();
    portENTER_CRITICAL(&pms_frame_lock);
    reading.sample = *sample;
    reading.sample_at = now;
    portEXIT_CRITICAL(&pms_frame_lock);
    printf(CONTROL "SAMPLE " SAMPLE_FIELDS "\n"
           "PMS_LOG uptime=%" PRIu32 " PM1.0=%u PM2.5=%u PM10=%u ug/m3 T=%.1f C RH=%.1f%%\n",
           SAMPLE_ARGS(sample), sample->uptime, (unsigned)sample->values.pm1,
           (unsigned)sample->values.pm25, (unsigned)sample->values.pm10,
           sample->values.temperature_tenths / 10.0, sample->values.humidity_tenths / 10.0);
}

static void send_history(uint64_t request, uint64_t after)
{
    size_t count;
    uint64_t next;
    esp_err_t err = sample_log_read(after, history, HISTORY_BATCH, &next, &count);
    if (err != ESP_OK) {
        next = after;
        count = 0;
    }
    printf(CONTROL "HISTORY_BEGIN %" PRIu64 " %" PRIu64 " %u %d\n",
           request, next, (unsigned)count, err);
    for (size_t i = 0; i < count; ++i) {
        logged_sample_t *sample = &history[i];
        uint32_t now = collector_utc_seconds();
        uint32_t uptime = (uint32_t)(esp_timer_get_time() / 1000000);
        if (!sample->utc && sample->boot == event_log_boot() && now && uptime >= sample->uptime) {
            sample->utc = now - (uptime - sample->uptime);
        }
        printf(CONTROL "HISTORY_SAMPLE " SAMPLE_FIELDS "\n", SAMPLE_ARGS(sample));
    }
    printf(CONTROL "HISTORY_END %" PRIu64 "\n", request);
}

static void send_logs(uint64_t request)
{
    device_event_t events[RECENT_EVENTS];
    size_t count;
    esp_err_t err = event_log_recent(events, RECENT_EVENTS, &count);
    if (err != ESP_OK) {
        count = 0;
    }
    printf(CONTROL "BEGIN %" PRIu64 " %u %d\n", request, (unsigned)count, err);
    for (size_t i = 0; i < count; ++i) {
        const device_event_t *event = &events[i];
        printf(CONTROL "EVENT %" PRIu32 " %" PRIu32 " %" PRIu32 " %" PRIu32 " %u %" PRId32 "\n",
               event->sequence, event->boot, event->uptime_seconds, event->utc_seconds,
               (unsigned)event->code, event->detail);
    }
    printf(CONTROL "END %" PRIu64 "\n", request);
}

static void handle_line(const char *line)
{
    const char *parameter;
    if (strncmp(line, CONTROL "TIME ", sizeof(CONTROL "TIME ") - 1) == 0) {
        parameter = line + sizeof(CONTROL "TIME ") - 1;
        if (strlen(parameter) == 13 && strspn(parameter, "0123456789") == 13) {
            int64_t epoch_ms = strtoll(parameter, NULL, 10);
            esp_err_t err = collector_set_clock(epoch_ms, EVENT_CLOCK_GATEWAY);
            printf(CONTROL "SYNC %" PRId64 " %d\n", epoch_ms, err);
        }
    } else if (strncmp(line, CONTROL "LOGS ", sizeof(CONTROL "LOGS ") - 1) == 0) {
        parameter = line + sizeof(CONTROL "LOGS ") - 1;
        if (strlen(parameter) == 13 && strspn(parameter, "0123456789") == 13) {
            send_logs(strtoull(parameter, NULL, 10));
        }
    } else if (strcmp(line, CONTROL "PMS") == 0) {
        send_pms_frame();
    } else if (strcmp(line, CONTROL "LINK") == 0) {
        char code[320];
        if (lan_identity_code(code, sizeof(code)) > 0) {
            printf(CONTROL "LINK %s\n", code);
        }
    } else if (strncmp(line, CONTROL "READ ", sizeof(CONTROL "READ ") - 1) == 0) {
        parameter = line + sizeof(CONTROL "READ ") - 1;
        const char *cursor = strchr(parameter, ' ');
        if (cursor && cursor - parameter == 13 && strspn(parameter, "0123456789") == 13) {
            ++cursor;
            size_t length = strlen(cursor);
            if (length > 0 && length <= 13 && strspn(cursor, "0123456789") == length) {
                send_history(strtoull(parameter, NULL, 10), strtoull(cursor, NULL, 10));
            }
        }
    }
}

static void listen_gateway(void *unused)
{
    int64_t next_heartbeat = 0;
    char input[64];
    char line[64];
    size_t length = 0;
    bool overlong = false;
    for (;;) {
        int64_t now = esp_timer_get_time();
        if (now >= next_heartbeat) {
            heartbeat();
            next_heartbeat = now + HEARTBEAT_US;
        }
        ssize_t count = read(STDIN_FILENO, input, sizeof(input));
        for (ssize_t i = 0; i < count; ++i) {
            char ch = input[i];
            if (ch == '\n' || ch == '\r') {
                if (!overlong && length) {
                    line[length] = '\0';
                    handle_line(line);
                }
                length = 0;
                overlong = false;
            } else if (length == sizeof(line) - 1 || ch < ' ' || ch > '~') {
                overlong = true;
            } else if (!overlong) {
                line[length++] = ch;
            }
        }
        vTaskDelay(pdMS_TO_TICKS(50));
    }
}

esp_err_t gateway_console_start(void)
{
    return xTaskCreate(listen_gateway, "gateway_usb", 5120, NULL, 4, NULL) == pdPASS
           ? ESP_OK : ESP_ERR_NO_MEM;
}
