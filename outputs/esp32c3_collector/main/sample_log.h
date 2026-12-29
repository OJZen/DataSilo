#pragma once

#include <stdint.h>
#include <stddef.h>
#include "esp_err.h"
#include "pms5003t.h"

typedef struct {
    uint64_t id;
    uint32_t boot;
    uint32_t uptime;
    uint32_t utc;
    pms5003t_sample_t values;
} logged_sample_t;

esp_err_t sample_log_init(void);
esp_err_t sample_log_append(logged_sample_t *sample);
uint64_t sample_log_recent_cursor(size_t sectors);
esp_err_t sample_log_read(uint64_t after, logged_sample_t *out, size_t limit,
                          uint64_t *next, size_t *count);
