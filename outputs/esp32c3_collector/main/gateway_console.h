#pragma once

#include "esp_err.h"
#include "sample_log.h"

typedef enum {
    SENSOR_WAITING,
    SENSOR_WARMING,
    SENSOR_ONLINE,
    SENSOR_OFFLINE,
    SENSOR_ERROR,
    SENSOR_STALE,
} sensor_status_t;

typedef struct {
    logged_sample_t sample;
    int64_t sample_at;
    uint8_t frame[PMS5003T_FRAME_SIZE];
    int64_t frame_at;
} live_reading_t;

esp_err_t gateway_console_start(void);
const char *gateway_sensor_name(void);
void gateway_live_reading(live_reading_t *out);
void gateway_console_sensor(sensor_status_t status);
void gateway_console_pms_frame(const uint8_t frame[PMS5003T_FRAME_SIZE]);
void gateway_console_sample(const logged_sample_t *sample);
