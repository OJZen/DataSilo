#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"
#include "esp_wifi_types.h"

#define WIFI_PROFILE_LIMIT 8

typedef struct {
    uint32_t count;
    wifi_config_t entries[WIFI_PROFILE_LIMIT];
} wifi_profiles_t;

esp_err_t wifi_profiles_load(wifi_profiles_t *profiles);
bool wifi_profiles_can_save(const wifi_profiles_t *profiles, const uint8_t *ssid, size_t length);
esp_err_t wifi_profiles_save(wifi_profiles_t *profiles, const wifi_config_t *config);
