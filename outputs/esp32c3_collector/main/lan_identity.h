#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"

#define LAN_PORT 443
#define LAN_DISCOVERY_PORT 45127
#define LAN_OWNER_HEADER "X-Collector-Owner"
#define LAN_ID_HEADER "X-Collector-Id"
#define LAN_TIME_HEADER "X-Collector-Epoch-Ms"

typedef struct {
    uint16_t cert_size;
    uint16_t key_size;
    uint8_t cert[512];
    uint8_t key[192];
} lan_tls_identity_t;

esp_err_t lan_identity_init(void);
const lan_tls_identity_t *lan_identity_tls(void);
const char *lan_device_id(void);
int lan_identity_authorize(const char *token, const char *owner, bool claim);
esp_err_t lan_identity_reset(void);
int lan_identity_code(char *output, size_t size);
