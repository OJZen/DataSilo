#pragma once

#include <stdint.h>

typedef enum {
    EPAPER_OVERVIEW,
    EPAPER_LARGE,
    EPAPER_TREND,
    EPAPER_DEVICE,
    EPAPER_SETUP,
    EPAPER_START_SETUP,
} epaper_page_t;

void epaper_draw_page(uint8_t *frame, epaper_page_t page);
