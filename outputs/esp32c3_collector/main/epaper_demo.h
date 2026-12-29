#pragma once

#include <stdint.h>
#include "esp_err.h"

enum {
    EPAPER_WIDTH = 400,
    EPAPER_HEIGHT = 300,
    EPAPER_PLANE_BYTES = EPAPER_WIDTH / 8 * EPAPER_HEIGHT,
};

esp_err_t epaper_refresh(const uint8_t *frame);
