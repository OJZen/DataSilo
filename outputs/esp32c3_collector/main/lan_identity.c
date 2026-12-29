#include <stdbool.h>
#include <stdio.h>
#include <string.h>

#include "esp_mac.h"
#include "esp_random.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "mbedtls/pk.h"
#include "mbedtls/x509_crt.h"
#include "nvs.h"
#include "psa/crypto.h"

#include "lan_identity.h"
#include "network.h"

#define HEX_SECRET_SIZE 64
#define SECRET_SIZE (HEX_SECRET_SIZE + 1)
#define NAMESPACE "gateway_link"

typedef struct {
    char token[SECRET_SIZE];
    char owner[SECRET_SIZE];
} binding_t;

static lan_tls_identity_t tls_id;
static binding_t binding;
static char fingerprint[SECRET_SIZE];
static char device_id[16];
static StaticSemaphore_t guard_mem;
static SemaphoreHandle_t guard;

static void encode_hex(char *output, const uint8_t *bytes, size_t size)
{
    static const char digits[] = "0123456789abcdef";
    for (size_t i = 0; i < size; ++i) {
        output[i * 2] = digits[bytes[i] >> 4];
        output[i * 2 + 1] = digits[bytes[i] & 15];
    }
    output[size * 2] = 0;
}

static bool valid_secret(const char *value)
{
    return value[HEX_SECRET_SIZE] == 0 && strspn(value, "0123456789abcdef") == HEX_SECRET_SIZE;
}

static bool same_secret(const char *a, const char *b)
{
    unsigned difference = 0;
    for (size_t i = 0; i < SECRET_SIZE; ++i) {
        difference |= (unsigned char)a[i] ^ (unsigned char)b[i];
    }
    return difference == 0;
}

static esp_err_t put(nvs_handle_t store, const char *name, const void *value, size_t size)
{
    esp_err_t err = nvs_set_blob(store, name, value, size);
    return err == ESP_OK ? nvs_commit(store) : err;
}

static void generate_token(char token[SECRET_SIZE])
{
    uint8_t raw[32];
    esp_fill_random(raw, sizeof(raw));
    encode_hex(token, raw, sizeof(raw));
}

static esp_err_t generate_identity(void)
{
    psa_key_attributes_t attrs = PSA_KEY_ATTRIBUTES_INIT;
    psa_set_key_type(&attrs, PSA_KEY_TYPE_ECC_KEY_PAIR(PSA_ECC_FAMILY_SECP_R1));
    psa_set_key_bits(&attrs, 256);
    psa_set_key_algorithm(&attrs, PSA_ALG_ECDSA(PSA_ALG_SHA_256));
    psa_set_key_usage_flags(&attrs, PSA_KEY_USAGE_SIGN_HASH | PSA_KEY_USAGE_EXPORT);
    mbedtls_svc_key_id_t key_id = MBEDTLS_SVC_KEY_ID_INIT;
    psa_status_t status = psa_generate_key(&attrs, &key_id);
    psa_reset_key_attributes(&attrs);
    if (status != PSA_SUCCESS) {
        return ESP_FAIL;
    }

    mbedtls_pk_context key;
    mbedtls_x509write_cert certificate;
    mbedtls_pk_init(&key);
    mbedtls_x509write_crt_init(&certificate);
    uint8_t serial[16];
    esp_fill_random(serial, sizeof(serial));
    serial[0] = (serial[0] & 0x7f) | 1;
    char name[32];
    snprintf(name, sizeof(name), "CN=%s", device_id);
    mbedtls_x509write_crt_set_version(&certificate, MBEDTLS_X509_CRT_VERSION_3);
    mbedtls_x509write_crt_set_md_alg(&certificate, MBEDTLS_MD_SHA256);
    mbedtls_x509write_crt_set_subject_key(&certificate, &key);
    mbedtls_x509write_crt_set_issuer_key(&certificate, &key);

    int result = mbedtls_pk_copy_from_psa(key_id, &key);
    if (result == 0) {
        result = mbedtls_x509write_crt_set_subject_name(&certificate, name);
    }
    if (result == 0) {
        result = mbedtls_x509write_crt_set_issuer_name(&certificate, name);
    }
    if (result == 0) {
        result = mbedtls_x509write_crt_set_serial_raw(&certificate, serial, sizeof(serial));
    }
    if (result == 0) {
        result = mbedtls_x509write_crt_set_validity(&certificate, "20240101000000", "20491231235959");
    }
    if (result == 0) {
        result = mbedtls_x509write_crt_der(&certificate, tls_id.cert, sizeof(tls_id.cert));
    }
    if (result > 0) {
        tls_id.cert_size = (uint16_t)result;
        memmove(tls_id.cert, tls_id.cert + sizeof(tls_id.cert) - result, result);
        result = mbedtls_pk_write_key_der(&key, tls_id.key, sizeof(tls_id.key));
        if (result > 0) {
            tls_id.key_size = (uint16_t)result;
            memmove(tls_id.key, tls_id.key + sizeof(tls_id.key) - result, result);
        }
    }
    mbedtls_x509write_crt_free(&certificate);
    mbedtls_pk_free(&key);
    psa_destroy_key(key_id);
    return tls_id.cert_size && tls_id.key_size ? ESP_OK : ESP_FAIL;
}

static esp_err_t calculate_pin(void)
{
    mbedtls_x509_crt cert;
    mbedtls_x509_crt_init(&cert);
    int result = mbedtls_x509_crt_parse_der(&cert, tls_id.cert, tls_id.cert_size);
    if (result != 0) {
        mbedtls_x509_crt_free(&cert);
        return ESP_FAIL;
    }
    uint8_t digest[32];
    size_t written = 0;
    psa_status_t status = psa_hash_compute(PSA_ALG_SHA_256, cert.pk_raw.p, cert.pk_raw.len,
                                           digest, sizeof(digest), &written);
    mbedtls_x509_crt_free(&cert);
    if (status != PSA_SUCCESS || written != sizeof(digest)) {
        return ESP_FAIL;
    }
    encode_hex(fingerprint, digest, sizeof(digest));
    return ESP_OK;
}

esp_err_t lan_identity_init(void)
{
    uint8_t mac[6];
    esp_err_t err = esp_read_mac(mac, ESP_MAC_WIFI_STA);
    if (err != ESP_OK || psa_crypto_init() != PSA_SUCCESS) {
        return ESP_FAIL;
    }
    memcpy(device_id, "c3-", 3);
    encode_hex(device_id + 3, mac, sizeof(mac));

    nvs_handle_t store;
    err = nvs_open(NAMESPACE, NVS_READWRITE, &store);
    if (err != ESP_OK) {
        return err;
    }
    size_t size = sizeof(tls_id);
    err = nvs_get_blob(store, "tls_v1", &tls_id, &size);
    if (err == ESP_ERR_NVS_NOT_FOUND) {
        err = generate_identity();
        if (err == ESP_OK) {
            err = put(store, "tls_v1", &tls_id, sizeof(tls_id));
        }
    } else if (err == ESP_OK &&
               (size != sizeof(tls_id) || !tls_id.cert_size || tls_id.cert_size > sizeof(tls_id.cert) ||
                !tls_id.key_size || tls_id.key_size > sizeof(tls_id.key))) {
        err = ESP_ERR_INVALID_SIZE;
    }
    if (err == ESP_OK) {
        err = calculate_pin();
    }
    if (err == ESP_OK) {
        size = sizeof(binding);
        err = nvs_get_blob(store, "binding_v1", &binding, &size);
        if (err == ESP_ERR_NVS_NOT_FOUND) {
            generate_token(binding.token);
            err = put(store, "binding_v1", &binding, sizeof(binding));
        } else if (err == ESP_OK &&
                   (size != sizeof(binding) || !valid_secret(binding.token) ||
                    (binding.owner[0] && !valid_secret(binding.owner)))) {
            err = ESP_ERR_INVALID_RESPONSE;
        }
    }
    nvs_close(store);
    if (err == ESP_OK) {
        guard = xSemaphoreCreateMutexStatic(&guard_mem);
    }
    return err;
}

const lan_tls_identity_t *lan_identity_tls(void) { return guard ? &tls_id : NULL; }
const char *lan_device_id(void) { return device_id; }

static esp_err_t update_binding(const binding_t *updated)
{
    nvs_handle_t store;
    esp_err_t err = nvs_open(NAMESPACE, NVS_READWRITE, &store);
    if (err == ESP_OK) {
        err = put(store, "binding_v1", updated, sizeof(*updated));
        nvs_close(store);
    }
    if (err == ESP_OK) {
        binding = *updated;
    }
    return err;
}

int lan_identity_authorize(const char *token, const char *owner, bool claim)
{
    if (!guard) {
        return 503;
    }
    xSemaphoreTake(guard, portMAX_DELAY);
    int result = 403;
    if (!valid_secret(token) || !same_secret(token, binding.token)) {
        result = 401;
    } else if (!valid_secret(owner)) {
        result = 403;
    } else if (same_secret(owner, binding.owner)) {
        result = 200;
    } else if (binding.owner[0]) {
        result = 409;
    } else if (claim) {
        binding_t next = binding;
        memcpy(next.owner, owner, sizeof(next.owner));
        result = update_binding(&next) == ESP_OK ? 200 : 500;
    }
    xSemaphoreGive(guard);
    return result;
}

esp_err_t lan_identity_reset(void)
{
    if (!guard) {
        return ESP_ERR_INVALID_STATE;
    }
    binding_t next = {0};
    generate_token(next.token);
    xSemaphoreTake(guard, portMAX_DELAY);
    esp_err_t err = update_binding(&next);
    xSemaphoreGive(guard);
    return err;
}

int lan_identity_code(char *output, size_t size)
{
    if (!guard) {
        return -1;
    }
    char ip[16] = "";
    int rssi;
    collector_network_status(ip, sizeof(ip), &rssi);
    char endpoint[24] = "";
    if (ip[0]) {
        snprintf(endpoint, sizeof(endpoint), "%s:%u", ip, LAN_PORT);
    }
    xSemaphoreTake(guard, portMAX_DELAY);
    int length = snprintf(output, size,
        "{\"type\":\"esp-collector\",\"v\":1,\"device_id\":\"%s\",\"endpoint\":\"%s\","
        "\"pin\":\"%s\",\"token\":\"%s\",\"bound\":%s}",
        device_id, endpoint, fingerprint, binding.token, binding.owner[0] ? "true" : "false");
    xSemaphoreGive(guard);
    return length > 0 && (size_t)length < size ? length : -1;
}
