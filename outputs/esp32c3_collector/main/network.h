#pragma once

#include <stdbool.h>
#include <stddef.h>
#include "esp_err.h"

esp_err_t collector_network_start(void);
bool collector_network_has_ip(void);
void collector_network_status(char *address, size_t size, int *rssi);

typedef enum {
    COLLECTOR_SETUP_IDLE,
    COLLECTOR_SETUP_ACTIVE,
    COLLECTOR_SETUP_SAVED,
    COLLECTOR_SETUP_ENDED,
    COLLECTOR_SETUP_FAILED,
} collector_setup_state_t;

enum { COLLECTOR_SETUP_QR_CAPACITY = 160 };

collector_setup_state_t collector_network_setup_state(void);
bool collector_network_setup_had_profiles(void);
bool collector_network_setup_qr(char *payload, size_t size);
void collector_network_cancel_setup(void);
esp_err_t collector_network_reopen_setup(void);
