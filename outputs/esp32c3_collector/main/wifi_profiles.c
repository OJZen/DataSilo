#include "wifi_profiles.h"

#include <stdlib.h>
#include <string.h>
#include "nvs.h"

#define PROFILE_NAMESPACE "collector"
#define PROFILE_KEY "wifi_bank_v2"
#define NATIVE_KEY "wifi_bank_v1"
#define LEGACY_KEY "wifi_v1"

// BLE provisioning configures credentials and scan mode. Keep the station's
// normalized security settings and any channel or BSSID hint across upgrades.
typedef struct {
    uint8_t ssid[32];
    uint8_t password[64];
    uint8_t bssid[6];
    uint8_t channel;
    uint8_t options;
    uint8_t authmode;
    int8_t min_rssi;
} saved_station_t;

typedef struct {
    uint8_t count;
    saved_station_t entries[WIFI_PROFILE_LIMIT];
} saved_bank_t;

enum {
    PINNED_BSSID = 1,
    SCAN_ALL_CHANNELS = 2,
    PMF_CAPABLE = 4,
    PMF_REQUIRED = 8,
};

_Static_assert(sizeof(saved_station_t) == 106 && sizeof(saved_bank_t) == 849,
               "Wi-Fi credential storage layout changed");

static esp_err_t persist(const wifi_profiles_t *profiles)
{
    saved_bank_t bank = {.count = (uint8_t)profiles->count};
    for (size_t i = 0; i < bank.count; ++i) {
        const wifi_sta_config_t *sta = &profiles->entries[i].sta;
        saved_station_t *entry = &bank.entries[i];
        memcpy(entry->ssid, sta->ssid, sizeof(entry->ssid));
        memcpy(entry->password, sta->password, sizeof(entry->password));
        memcpy(entry->bssid, sta->bssid, sizeof(entry->bssid));
        entry->channel = sta->channel;
        entry->options = (sta->bssid_set ? PINNED_BSSID : 0) |
                         (sta->scan_method == WIFI_ALL_CHANNEL_SCAN ? SCAN_ALL_CHANNELS : 0) |
                         (sta->pmf_cfg.capable ? PMF_CAPABLE : 0) |
                         (sta->pmf_cfg.required ? PMF_REQUIRED : 0);
        entry->authmode = (uint8_t)sta->threshold.authmode;
        entry->min_rssi = sta->threshold.rssi;
    }
    nvs_handle_t nvs;
    esp_err_t err = nvs_open(PROFILE_NAMESPACE, NVS_READWRITE, &nvs);
    if (err == ESP_OK) {
        err = nvs_set_blob(nvs, PROFILE_KEY, &bank, sizeof(bank));
        if (err == ESP_OK) {
            err = nvs_commit(nvs);
        }
        nvs_close(nvs);
    }
    return err;
}

static size_t ssid_length(const wifi_config_t *config)
{
    return strnlen((const char *)config->sta.ssid, sizeof(config->sta.ssid));
}

static size_t find_profile(const wifi_profiles_t *profiles, const uint8_t *ssid, size_t length)
{
    for (size_t i = 0; i < profiles->count; ++i) {
        const wifi_config_t *entry = &profiles->entries[i];
        if (ssid_length(entry) == length && memcmp(entry->sta.ssid, ssid, length) == 0) {
            return i;
        }
    }
    return profiles->count;
}

static bool profiles_valid(const wifi_profiles_t *profiles)
{
    if (profiles->count == 0 || profiles->count > WIFI_PROFILE_LIMIT) {
        return false;
    }
    for (size_t i = 0; i < profiles->count; ++i) {
        const wifi_config_t *entry = &profiles->entries[i];
        if (!ssid_length(entry) || find_profile(profiles, entry->sta.ssid, ssid_length(entry)) != i) {
            return false;
        }
    }
    return true;
}

static esp_err_t decode_bank(wifi_profiles_t *profiles, const saved_bank_t *bank)
{
    if (!bank->count || bank->count > WIFI_PROFILE_LIMIT) {
        return ESP_ERR_INVALID_RESPONSE;
    }
    profiles->count = bank->count;
    for (size_t i = 0; i < profiles->count; ++i) {
        const saved_station_t *entry = &bank->entries[i];
        wifi_sta_config_t *sta = &profiles->entries[i].sta;
        if (entry->authmode >= WIFI_AUTH_MAX) {
            return ESP_ERR_INVALID_RESPONSE;
        }
        memcpy(sta->ssid, entry->ssid, sizeof(entry->ssid));
        memcpy(sta->password, entry->password, sizeof(entry->password));
        memcpy(sta->bssid, entry->bssid, sizeof(entry->bssid));
        sta->channel = entry->channel;
        sta->bssid_set = (entry->options & PINNED_BSSID) != 0;
        sta->scan_method = entry->options & SCAN_ALL_CHANNELS ? WIFI_ALL_CHANNEL_SCAN : WIFI_FAST_SCAN;
        sta->pmf_cfg.capable = (entry->options & PMF_CAPABLE) != 0;
        sta->pmf_cfg.required = (entry->options & PMF_REQUIRED) != 0;
        sta->threshold.authmode = entry->authmode;
        sta->threshold.rssi = entry->min_rssi;
    }
    return profiles_valid(profiles) ? ESP_OK : ESP_ERR_INVALID_RESPONSE;
}

esp_err_t wifi_profiles_load(wifi_profiles_t *profiles)
{
    memset(profiles, 0, sizeof(*profiles));
    nvs_handle_t nvs;
    esp_err_t err = nvs_open(PROFILE_NAMESPACE, NVS_READONLY, &nvs);
    if (err != ESP_OK) {
        return err == ESP_ERR_NVS_NOT_FOUND ? ESP_OK : err;
    }

    saved_bank_t bank;
    size_t size = sizeof(bank);
    err = nvs_get_blob(nvs, PROFILE_KEY, &bank, &size);
    if (err != ESP_ERR_NVS_NOT_FOUND) {
        nvs_close(nvs);
        if (err == ESP_OK) {
            err = size == sizeof(bank) ? decode_bank(profiles, &bank) : ESP_ERR_INVALID_RESPONSE;
        }
        if (err != ESP_OK) {
            memset(profiles, 0, sizeof(*profiles));
        }
        return err;
    }

    size = sizeof(*profiles);
    err = nvs_get_blob(nvs, NATIVE_KEY, profiles, &size);
    if (err == ESP_OK && (size != sizeof(*profiles) || !profiles_valid(profiles))) {
        err = ESP_ERR_INVALID_RESPONSE;
    }
    if (err != ESP_OK) {
        memset(profiles, 0, sizeof(*profiles));
        wifi_config_t *legacy = &profiles->entries[0];
        size = sizeof(*legacy);
        esp_err_t old = nvs_get_blob(nvs, LEGACY_KEY, legacy, &size);
        if (old == ESP_OK && size == sizeof(*legacy) && ssid_length(legacy)) {
            profiles->count = 1;
            err = ESP_OK;
        } else if (err == ESP_ERR_NVS_NOT_FOUND) {
            err = old == ESP_ERR_NVS_NOT_FOUND ? ESP_OK : ESP_ERR_INVALID_RESPONSE;
        }
    }
    nvs_close(nvs);
    if (err != ESP_OK) {
        memset(profiles, 0, sizeof(*profiles));
        return err;
    }
    return profiles->count ? persist(profiles) : ESP_OK;
}

bool wifi_profiles_can_save(const wifi_profiles_t *profiles, const uint8_t *ssid, size_t length)
{
    return length > 0 && length <= sizeof(profiles->entries[0].sta.ssid) &&
           (profiles->count < WIFI_PROFILE_LIMIT || find_profile(profiles, ssid, length) < profiles->count);
}

esp_err_t wifi_profiles_save(wifi_profiles_t *profiles, const wifi_config_t *config)
{
    size_t length = ssid_length(config);
    if (!length) {
        return ESP_ERR_INVALID_ARG;
    }
    size_t index = find_profile(profiles, config->sta.ssid, length);
    if (index == WIFI_PROFILE_LIMIT) {
        return ESP_ERR_INVALID_SIZE;
    }
    wifi_profiles_t *updated = malloc(sizeof(*updated));
    if (!updated) {
        return ESP_ERR_NO_MEM;
    }
    *updated = *profiles;
    memmove(&updated->entries[1], &updated->entries[0], index * sizeof(updated->entries[0]));
    updated->entries[0] = *config;
    if (index == updated->count) {
        ++updated->count;
    }

    esp_err_t err = persist(updated);
    if (err == ESP_OK) {
        *profiles = *updated;
    }
    free(updated);
    return err;
}
