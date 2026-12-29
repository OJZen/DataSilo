#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define PMS5003T_FRAME_SIZE 32

typedef struct {
    uint8_t frame[PMS5003T_FRAME_SIZE];
    size_t used;
} pms5003t_parser_t;

typedef struct {
    uint16_t pm1;
    uint16_t pm25;
    uint16_t pm10;
    int16_t temperature_tenths;
    uint16_t humidity_tenths;
    uint8_t error_code;
} pms5003t_sample_t;

// Returns true and updates sample only after a complete, checksum-valid frame.
bool pms5003t_push(pms5003t_parser_t *parser, uint8_t byte, pms5003t_sample_t *sample);
