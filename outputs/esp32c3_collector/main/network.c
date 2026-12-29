#include "network.h"

#include <inttypes.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "driver/gpio.h"
#include "esp_check.h"
#include "esp_event.h"
#include "esp_log.h"
#include "esp_mac.h"
#include "esp_netif.h"
#include "esp_random.h"
#include "esp_srp.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"
#include "network_provisioning/manager.h"
#include "network_provisioning/scheme_ble.h"
#include "nvs.h"
#include "protocomm_ble.h"

#include "event_log.h"
#include "lan_identity.h"
#include "lan_server.h"
#include "network_time.h"
#include "wifi_profiles.h"

#define SETUP_USER "collector"
#define RESET_BUTTON GPIO_NUM_9
#define SETUP_WINDOW_MS 600000
#define RESET_HOLD_MS 4000
#define WIFI_CONNECT_TIMEOUT_US INT64_C(15000000)
#define WIFI_NEXT_PROFILE_DELAY_US INT64_C(700000)
#define WIFI_RETRY_ROUND_DELAY_US INT64_C(5000000)
#define SETUP_RESULT_WAIT_SECONDS 30u
#define SETUP_DISCONNECT_SECONDS 5u

enum { SAVE_PENDING, SAVE_FAILED = -1, SAVE_FULL = -2 };

static const char *TAG = "network";
static atomic_bool provisioning;
static atomic_bool has_ip;
static atomic_uint wifi_disconnects;
static atomic_int setup_result;
static atomic_uint setup_close_at;
static atomic_uint setup_disconnected_at;
static atomic_uint setup_retry_until;
static atomic_bool setup_connected;
static atomic_bool setup_attempted;
static atomic_bool setup_cancel_requested;
static atomic_bool setup_failed;
static char *setup_salt;
static char *setup_verifier;
static network_prov_security2_params_t setup_security;
static wifi_profiles_t profiles;
static SemaphoreHandle_t profiles_mutex;
static bool setup_joined;
static bool setup_has_saved_wifi;
static char setup_qr[COLLECTOR_SETUP_QR_CAPACITY];
static portMUX_TYPE setup_qr_lock = portMUX_INITIALIZER_UNLOCKED;
static esp_netif_t *station;

static esp_err_t request_setup_on_boot(uint8_t value)
{
    nvs_handle_t handle;
    esp_err_t err = nvs_open("collector", NVS_READWRITE, &handle);
    if (err != ESP_OK) {
        return err;
    }
    err = nvs_set_u8(handle, "setup_next", value);
    if (err == ESP_OK) {
        err = nvs_commit(handle);
    }
    nvs_close(handle);
    return err;
}

static bool setup_requested_on_boot(void)
{
    nvs_handle_t handle;
    if (nvs_open("collector", NVS_READONLY, &handle) != ESP_OK) {
        return false;
    }
    uint8_t setup_next = 0;
    nvs_get_u8(handle, "setup_next", &setup_next);
    nvs_close(handle);
    return setup_next == 1;
}

static void wifi_event(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    static int last_reason = -1;
    static int64_t last_disconnect;
    if (base == WIFI_EVENT && id == WIFI_EVENT_STA_DISCONNECTED) {
        const wifi_event_sta_disconnected_t *event = data;
        bool was_connected = atomic_exchange(&has_ip, false);
        atomic_fetch_add(&wifi_disconnects, 1u);
        int64_t now = esp_timer_get_time();
        if (was_connected || last_reason != event->reason || now - last_disconnect >= INT64_C(60000000)) {
            event_log_write(EVENT_WIFI_DISCONNECTED, event->reason);
            last_reason = event->reason;
            last_disconnect = now;
        }
    } else if (base == IP_EVENT && id == IP_EVENT_STA_GOT_IP) {
        const ip_event_got_ip_t *event = data;
        if (!atomic_exchange(&has_ip, true)) {
            event_log_write(EVENT_WIFI_CONNECTED, 0);
        }
        printf("COLLECTOR_IP " IPSTR "\n", IP2STR(&event->ip_info.ip));
    } else if (base == IP_EVENT && id == IP_EVENT_STA_LOST_IP) {
        if (atomic_exchange(&has_ip, false) && !atomic_load(&provisioning)) {
            esp_wifi_disconnect();
        }
    }
}

bool collector_network_has_ip(void)
{
    return atomic_load(&has_ip);
}

void collector_network_status(char *address, size_t size, int *rssi)
{
    if (!collector_network_has_ip()) {
        return;
    }
    esp_netif_ip_info_t ip;
    if (esp_netif_get_ip_info(station, &ip) == ESP_OK && ip.ip.addr) {
        snprintf(address, size, IPSTR, IP2STR(&ip.ip));
    }
    wifi_ap_record_t access_point;
    if (esp_wifi_sta_get_ap_info(&access_point) == ESP_OK) {
        *rssi = access_point.rssi;
    }
}

collector_setup_state_t collector_network_setup_state(void)
{
    if (atomic_load(&setup_result) > 0) {
        return COLLECTOR_SETUP_SAVED;
    }
    if (atomic_load(&provisioning)) {
        return COLLECTOR_SETUP_ACTIVE;
    }
    if (atomic_load(&setup_failed) || atomic_load(&setup_result) < 0) {
        return COLLECTOR_SETUP_FAILED;
    }
    return atomic_load(&setup_attempted) ? COLLECTOR_SETUP_ENDED : COLLECTOR_SETUP_IDLE;
}

bool collector_network_setup_had_profiles(void)
{
    return setup_has_saved_wifi;
}

bool collector_network_setup_qr(char *payload, size_t size)
{
    if (size < sizeof(setup_qr)) {
        return false;
    }
    portENTER_CRITICAL(&setup_qr_lock);
    bool available = collector_network_setup_state() == COLLECTOR_SETUP_ACTIVE &&
                     !atomic_load(&setup_cancel_requested) && setup_qr[0] != 0;
    if (available) {
        memcpy(payload, setup_qr, sizeof(setup_qr));
    }
    portEXIT_CRITICAL(&setup_qr_lock);
    return available;
}

void collector_network_cancel_setup(void)
{
    atomic_store(&setup_cancel_requested, true);
}

esp_err_t collector_network_reopen_setup(void)
{
    ESP_RETURN_ON_ERROR(request_setup_on_boot(1), TAG, "save setup request");
    esp_restart();
    return ESP_OK;
}

static void provision_event(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    switch (id) {
    case NETWORK_PROV_WIFI_CRED_RECV:
        atomic_store(&setup_retry_until, 0);
        break;
    case NETWORK_PROV_WIFI_CRED_FAIL:
        atomic_store(&setup_failed, true);
        ESP_LOGW(TAG, "Wi-Fi association failed; retry in the app");
        event_log_write(EVENT_WIFI_SETUP_FAILED, *(const network_prov_wifi_sta_fail_reason_t *)data);
        if (setup_has_saved_wifi && atomic_load(&setup_connected)) {
            atomic_store(&setup_retry_until,
                         (unsigned)(esp_timer_get_time() / 1000000) + SETUP_RESULT_WAIT_SECONDS);
        }
        break;
    case NETWORK_PROV_WIFI_CRED_SUCCESS: {
        if (atomic_load(&setup_result) != SAVE_PENDING) {
            break;
        }
        wifi_config_t connected;
        esp_err_t err = esp_wifi_get_config(WIFI_IF_STA, &connected);
        uint32_t saved = 0;
        if (err == ESP_OK) {
            xSemaphoreTake(profiles_mutex, portMAX_DELAY);
            err = wifi_profiles_save(&profiles, &connected);
            saved = profiles.count;
            xSemaphoreGive(profiles_mutex);
        }
        if (err == ESP_OK) {
            setup_joined = true;
            ESP_LOGI(TAG, "Wi-Fi saved (%" PRIu32 "/%u)", saved, (unsigned)WIFI_PROFILE_LIMIT);
            event_log_write(EVENT_WIFI_SETUP_SAVED, 0);
        } else {
            ESP_LOGE(TAG, "Could not save Wi-Fi configuration: %s", esp_err_to_name(err));
            event_log_write(EVENT_WIFI_SETUP_FAILED, err);
        }
        atomic_store(&setup_close_at, (unsigned)(esp_timer_get_time() / 1000000) + SETUP_RESULT_WAIT_SECONDS);
        atomic_store(&setup_result, err == ESP_OK ? (int)saved : (err == ESP_ERR_INVALID_SIZE ? SAVE_FULL : SAVE_FAILED));
        break;
    }
    case NETWORK_PROV_END:
        network_prov_mgr_deinit();
        free(setup_salt);
        free(setup_verifier);
        setup_salt = NULL;
        setup_verifier = NULL;
        if (!setup_joined) {
            esp_wifi_disconnect();
            atomic_store(&has_ip, false);
        }
        atomic_store(&provisioning, false);
        ESP_LOGI(TAG, "BLE provisioning closed");
        break;
    default:
        break;
    }
}

static void ble_event(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    if (!atomic_load(&provisioning)) {
        return;
    }
    if (id == PROTOCOMM_TRANSPORT_BLE_CONNECTED) {
        atomic_store(&setup_connected, true);
        atomic_store(&setup_disconnected_at, 0);
    } else if (id == PROTOCOMM_TRANSPORT_BLE_DISCONNECTED) {
        atomic_store(&setup_connected, false);
        if (setup_has_saved_wifi && atomic_load(&setup_result) == SAVE_PENDING) {
            atomic_store(&setup_disconnected_at,
                         (unsigned)(esp_timer_get_time() / 1000000) + SETUP_DISCONNECT_SECONDS);
        }
    }
}

static esp_err_t setup_reply(const char *text, uint8_t **output, ssize_t *output_len)
{
    *output = (uint8_t *)strdup(text);
    if (!*output) {
        return ESP_ERR_NO_MEM;
    }
    *output_len = strlen(text);
    return ESP_OK;
}

static esp_err_t setup_lan_link(uint32_t session_id, const uint8_t *input, ssize_t input_len,
                                uint8_t **output, ssize_t *output_len, void *context)
{
    if (!input) {
        return ESP_ERR_INVALID_ARG;
    }
    if (input_len == 5 && memcmp(input, "reset", 5) == 0) {
        esp_err_t err = lan_identity_reset();
        if (err != ESP_OK) {
            return err;
        }
    } else if (input_len != 4 || memcmp(input, "info", 4) != 0) {
        return ESP_ERR_INVALID_ARG;
    }
    char code[320];
    if (lan_identity_code(code, sizeof(code)) < 0) {
        return ESP_ERR_INVALID_STATE;
    }
    return setup_reply(code, output, output_len);
}

static esp_err_t set_clock(uint32_t session_id, const uint8_t *input, ssize_t input_len,
                           uint8_t **output, ssize_t *output_len, void *context)
{
    bool legacy = input_len == 10;
    if (!input || (!legacy && (input_len < 12 || input_len > 43 || input[10] != '\n' ||
                              memchr(input + 11, '\0', input_len - 11)))) {
        return ESP_ERR_INVALID_ARG;
    }
    uint64_t epoch = 0;
    for (ssize_t i = 0; i < 10; ++i) {
        if (input[i] < '0' || input[i] > '9') {
            return ESP_ERR_INVALID_ARG;
        }
        epoch = epoch * 10 + (input[i] - '0');
    }
    xSemaphoreTake(profiles_mutex, portMAX_DELAY);
    bool can_save = legacy ? profiles.count < WIFI_PROFILE_LIMIT :
                             wifi_profiles_can_save(&profiles, input + 11, input_len - 11);
    xSemaphoreGive(profiles_mutex);
    if (!can_save) {
        return legacy ? ESP_ERR_INVALID_STATE : setup_reply("full", output, output_len);
    }
    esp_err_t err = collector_set_clock(epoch * 1000, EVENT_CLOCK_PHONE);
    if (err != ESP_OK) {
        return err;
    }
    return setup_reply("ok", output, output_len);
}

static esp_err_t read_save_result(uint32_t session_id, const uint8_t *input, ssize_t input_len,
                                  uint8_t **output, ssize_t *output_len, void *context)
{
    if (!input || input_len != 6 || memcmp(input, "status", 6)) {
        return ESP_ERR_INVALID_ARG;
    }
    int result = atomic_load(&setup_result);
    if (result == SAVE_PENDING) {
        return setup_reply("pending", output, output_len);
    }
    char response[24];
    const char *text = result == SAVE_FULL ? "full" : "failed";
    if (result > 0) {
        snprintf(response, sizeof(response), "saved %u", (unsigned)result);
        text = response;
    }
    esp_err_t err = setup_reply(text, output, output_len);
    if (err == ESP_OK) {
        atomic_store(&setup_close_at, (unsigned)(esp_timer_get_time() / 1000000) + 15u);
    }
    return err;
}

typedef struct {
    size_t profile;
    int64_t next_attempt;
    int64_t deadline;
    unsigned disconnects;
} reconnect_state_t;

static void reconnect_wifi(reconnect_state_t *state, int64_t now)
{
    if (collector_network_has_ip()) {
        state->deadline = 0;
        state->next_attempt = now;
        return;
    }
    if (state->deadline) {
        if (state->disconnects == atomic_load(&wifi_disconnects) && now < state->deadline) {
            return;  // Give association and DHCP time to finish.
        }
        if (now >= state->deadline) {
            esp_wifi_disconnect();
        }
        state->deadline = 0;
        ++state->profile;
        state->next_attempt = now + WIFI_NEXT_PROFILE_DELAY_US;
        return;
    }
    if (now < state->next_attempt) {
        return;
    }

    wifi_config_t candidate;
    xSemaphoreTake(profiles_mutex, portMAX_DELAY);
    size_t count = profiles.count;
    if (state->profile < count) {
        candidate = profiles.entries[state->profile];
    }
    xSemaphoreGive(profiles_mutex);
    if (!count) {
        return;
    }
    if (state->profile >= count) {
        state->profile = 0;
        state->next_attempt = now + WIFI_RETRY_ROUND_DELAY_US;
        return;
    }

    state->disconnects = atomic_load(&wifi_disconnects);
    esp_err_t err = esp_wifi_set_config(WIFI_IF_STA, &candidate);
    if (err == ESP_OK) {
        err = esp_wifi_connect();
    }
    if (err == ESP_OK) {
        state->deadline = now + WIFI_CONNECT_TIMEOUT_US;
    } else {
        ++state->profile;
        state->next_attempt = now + WIFI_NEXT_PROFILE_DELAY_US;
        ESP_LOGW(TAG, "Could not start Wi-Fi connection: %s", esp_err_to_name(err));
    }
}

static void network_maintenance(void *arg)
{
    int64_t pressed = -1;
    reconnect_state_t reconnect = {0};
    const int64_t window_end = esp_timer_get_time() + INT64_C(1000) * SETUP_WINDOW_MS;
    bool closing = false;
    int64_t next_qr = esp_timer_get_time() + INT64_C(10000000);

    for (;;) {
        int64_t now = esp_timer_get_time();
        network_time_update(collector_network_has_ip(), now);
        lan_server_update(collector_network_has_ip() && !atomic_load(&provisioning), now);
        if (!atomic_load(&provisioning) && setup_qr[0] != 0) {
            portENTER_CRITICAL(&setup_qr_lock);
            memset(setup_qr, 0, sizeof(setup_qr));
            portEXIT_CRITICAL(&setup_qr_lock);
        }
        if (gpio_get_level(RESET_BUTTON) == 0) {
            if (pressed < 0) {
                pressed = now;
            } else if (now - pressed >= INT64_C(1000) * RESET_HOLD_MS) {
                esp_err_t err = request_setup_on_boot(1);
                if (err != ESP_OK) {
                    ESP_LOGE(TAG, "Could not open Wi-Fi setup: %s", esp_err_to_name(err));
                }
                puts("Release BOOT to start a fresh setup session");
                do {
                    vTaskDelay(pdMS_TO_TICKS(50));
                } while (gpio_get_level(RESET_BUTTON) == 0);
                if (err == ESP_OK) {
                    esp_restart();
                }
                pressed = -1;
            }
        } else {
            pressed = -1;
        }

        if (atomic_load(&provisioning)) {
            unsigned close_at = atomic_load(&setup_close_at);
            unsigned cancel_at = atomic_load(&setup_disconnected_at);
            unsigned retry_until = atomic_load(&setup_retry_until);
            unsigned seconds = (unsigned)(now / 1000000);
            bool cancelled = !close_at && (atomic_load(&setup_cancel_requested) ||
                                           (cancel_at && seconds >= cancel_at) ||
                                           (retry_until && seconds >= retry_until));
            if (!closing && (now >= window_end || (close_at && seconds >= close_at) || cancelled)) {
                closing = true;
                if (cancelled) {
                    ESP_LOGI(TAG, "BLE setup ended before saving; reconnecting to saved Wi-Fi");
                    event_log_write(EVENT_WIFI_SETUP_CANCELLED, atomic_load(&setup_connected));
                } else if (!close_at) {
                    puts("BLE setup timed out; hold BOOT for 4 seconds while running to reopen");
                }
                network_prov_mgr_stop_provisioning();
            } else if (!closing && !close_at && now >= next_qr && setup_qr[0] != 0) {
                printf("PROV_QR %s\n", setup_qr);
                next_qr = now + INT64_C(10000000);
            }
        } else {
            reconnect_wifi(&reconnect, now);
        }
        vTaskDelay(pdMS_TO_TICKS(100));
    }
}

static esp_err_t start_ble_setup(void)
{
    const network_prov_mgr_config_t manager = {
        .scheme = network_prov_scheme_ble,
        .scheme_event_handler = NETWORK_PROV_SCHEME_BLE_EVENT_HANDLER_FREE_BTDM,
        .network_prov_wifi_conn_cfg = {.wifi_conn_attempts = 3},
    };
    ESP_RETURN_ON_ERROR(network_prov_mgr_init(manager), TAG, "BLE manager");
    const char *capabilities[] = {"multiple_networks"};
    ESP_RETURN_ON_ERROR(network_prov_mgr_set_app_info("wifi_store", "1", capabilities, 1), TAG, "BLE capabilities");
    ESP_RETURN_ON_ERROR(network_prov_mgr_disable_auto_stop(750), TAG, "BLE timeout");

    uint8_t mac[6];
    ESP_RETURN_ON_ERROR(esp_read_mac(mac, ESP_MAC_WIFI_STA), TAG, "station MAC");
    char name[16];
    snprintf(name, sizeof(name), "PROV_%02X%02X%02X", mac[3], mac[4], mac[5]);

    // Wi-Fi is started before generating the session password to enable the RF entropy source.
    uint8_t nonce[8];
    esp_fill_random(nonce, sizeof(nonce));
    char code[2 * sizeof(nonce) + 1];
    for (size_t i = 0; i < sizeof(nonce); ++i) {
        snprintf(code + i * 2, 3, "%02x", nonce[i]);
    }
    int verifier_length;
    ESP_RETURN_ON_ERROR(esp_srp_gen_salt_verifier(SETUP_USER, sizeof(SETUP_USER) - 1,
                                                code, sizeof(code) - 1, &setup_salt, 16,
                                                &setup_verifier, &verifier_length), TAG, "BLE verifier");
    setup_security = (network_prov_security2_params_t){
        .salt = setup_salt,
        .salt_len = 16,
        .verifier = setup_verifier,
        .verifier_len = verifier_length,
    };

    ESP_RETURN_ON_ERROR(network_prov_mgr_endpoint_create("clock"), TAG, "BLE clock endpoint");
    ESP_RETURN_ON_ERROR(network_prov_mgr_endpoint_create("wifi-result"), TAG, "BLE result endpoint");
    ESP_RETURN_ON_ERROR(network_prov_mgr_endpoint_create("collector-link"), TAG, "BLE gateway endpoint");
    ESP_RETURN_ON_ERROR(network_prov_mgr_start_provisioning(
        NETWORK_PROV_SECURITY_2, &setup_security, name, NULL), TAG, "BLE start");
    atomic_store(&provisioning, true);
    ESP_RETURN_ON_ERROR(network_prov_mgr_endpoint_register("clock", set_clock, NULL), TAG, "BLE clock handler");
    ESP_RETURN_ON_ERROR(network_prov_mgr_endpoint_register("wifi-result", read_save_result, NULL), TAG, "BLE result handler");
    ESP_RETURN_ON_ERROR(network_prov_mgr_endpoint_register("collector-link", setup_lan_link, NULL), TAG, "BLE gateway handler");

    // Expose the active credential through the attached USB console and local display.
    snprintf(setup_qr, sizeof(setup_qr),
             "{\"ver\":\"v1\",\"name\":\"%s\",\"username\":\"%s\","
             "\"pop\":\"%s\",\"transport\":\"ble\",\"security\":2}",
             name, SETUP_USER, code);
    printf("PROV_QR %s\n", setup_qr);
    puts("BLE setup is available for 10 minutes");
    memset(code, 0, sizeof(code));
    memset(nonce, 0, sizeof(nonce));
    return ESP_OK;
}

esp_err_t collector_network_start(void)
{
    const gpio_config_t button = {
        .pin_bit_mask = 1ULL << RESET_BUTTON,
        .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_ENABLE,
    };
    ESP_RETURN_ON_ERROR(gpio_config(&button), TAG, "BOOT button");
    ESP_RETURN_ON_ERROR(esp_netif_init(), TAG, "network interface");
    ESP_RETURN_ON_ERROR(esp_event_loop_create_default(), TAG, "event loop");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(WIFI_EVENT, WIFI_EVENT_STA_DISCONNECTED, wifi_event, NULL),
                        TAG, "Wi-Fi events");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(IP_EVENT, IP_EVENT_STA_GOT_IP, wifi_event, NULL),
                        TAG, "IP connection events");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(IP_EVENT, IP_EVENT_STA_LOST_IP, wifi_event, NULL),
                        TAG, "IP disconnect events");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(NETWORK_PROV_EVENT, ESP_EVENT_ANY_ID, provision_event, NULL),
                        TAG, "provisioning events");
    ESP_RETURN_ON_ERROR(esp_event_handler_register(PROTOCOMM_TRANSPORT_BLE_EVENT, ESP_EVENT_ANY_ID, ble_event, NULL),
                        TAG, "BLE transport events");

    station = esp_netif_create_default_wifi_sta();
    wifi_init_config_t config = WIFI_INIT_CONFIG_DEFAULT();
    ESP_RETURN_ON_ERROR(esp_wifi_init(&config), TAG, "Wi-Fi driver");
    ESP_RETURN_ON_ERROR(esp_wifi_set_storage(WIFI_STORAGE_RAM), TAG, "Wi-Fi storage mode");
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_STA), TAG, "Wi-Fi station mode");

    profiles_mutex = xSemaphoreCreateMutex();
    ESP_RETURN_ON_FALSE(profiles_mutex, ESP_ERR_NO_MEM, TAG, "Wi-Fi profile lock");
    esp_err_t loaded = wifi_profiles_load(&profiles);
    if (loaded != ESP_OK) {
        ESP_LOGW(TAG, "Could not load saved Wi-Fi profiles: %s", esp_err_to_name(loaded));
        event_log_write(EVENT_WIFI_LOAD_FAILED, loaded);
    }
    bool setup_requested = setup_requested_on_boot();
    if (setup_requested) {
        esp_err_t err = request_setup_on_boot(0);
        if (err != ESP_OK) {
            ESP_LOGW(TAG, "Could not clear BLE setup flag: %s", esp_err_to_name(err));
            event_log_write(EVENT_WIFI_SETUP_FAILED, err);
            setup_requested = false;
        }
    }
    wifi_config_t initial = {0};
    ESP_RETURN_ON_ERROR(esp_wifi_set_config(WIFI_IF_STA, &initial), TAG, "initial station config");
    ESP_RETURN_ON_ERROR(esp_wifi_start(), TAG, "Wi-Fi start");
    esp_err_t lan = lan_identity_init();
    if (lan != ESP_OK) {
        ESP_LOGE(TAG, "LAN identity unavailable: %s", esp_err_to_name(lan));
        event_log_write(EVENT_BOOT_NETWORK_FAILED, lan);
    }

    setup_has_saved_wifi = profiles.count > 0;
    esp_err_t setup = ESP_OK;
    if (profiles.count && !setup_requested) {
        ESP_LOGI(TAG, "Joining a saved Wi-Fi network (%" PRIu32 " profiles)", profiles.count);
    } else {
        atomic_store(&setup_attempted, true);
        setup = start_ble_setup();
        if (setup != ESP_OK) {
            atomic_store(&setup_failed, true);
            if (atomic_load(&provisioning)) {
                network_prov_mgr_stop_provisioning();
            } else {
                network_prov_mgr_deinit();
                free(setup_salt);
                free(setup_verifier);
            }
        }
    }
    ESP_RETURN_ON_FALSE(xTaskCreate(network_maintenance, "network", 4096, NULL, 4, NULL) == pdPASS,
                        ESP_ERR_NO_MEM, TAG, "network maintenance task");
    return setup;
}
