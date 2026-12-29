#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"

typedef enum {
    EVENT_BOOT = 1,
    EVENT_WIFI_CONNECTED,
    EVENT_WIFI_DISCONNECTED,
    EVENT_WIFI_SETUP_FAILED,
    EVENT_WIFI_SETUP_SAVED,
    EVENT_CLOCK_GATEWAY,
    EVENT_CLOCK_PHONE,
    EVENT_SENSOR_WARMING,
    EVENT_SENSOR_ONLINE,
    EVENT_SENSOR_OFFLINE,
    EVENT_SENSOR_ERROR,
    EVENT_UART_ERROR,
    EVENT_SAMPLE_WRITE_FAILED,
    EVENT_SAMPLE_WRITE_RECOVERED,
    EVENT_UART_RECOVERED,
    EVENT_CLOCK_SNTP,
    EVENT_BOOT_NVS_FAILED,
    EVENT_BOOT_SAMPLES_FAILED,
    EVENT_BOOT_NETWORK_FAILED,
    EVENT_WIFI_SETUP_CANCELLED,
    EVENT_WIFI_LOAD_FAILED,
} event_code_t;

typedef struct {
    uint32_t sequence;
    uint32_t boot;
    uint32_t uptime_seconds;
    uint32_t utc_seconds;
    int32_t detail;
    uint16_t code;
    uint16_t reserved;
} device_event_t;

uint32_t collector_utc_seconds(void);
esp_err_t collector_set_clock(int64_t epoch_ms, event_code_t source);
bool collector_gateway_clock_recent(void);
esp_err_t event_log_init(void);
uint32_t event_log_boot(void);
void event_log_write(event_code_t code, int32_t detail);
esp_err_t event_log_recent(device_event_t *events, size_t limit, size_t *count);
