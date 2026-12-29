#include <inttypes.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "esp_https_server.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "lwip/sockets.h"

#include "event_log.h"
#include "gateway_console.h"
#include "lan_identity.h"
#include "lan_server.h"
#include "network.h"
#include "sample_log.h"

#define BATCH_SIZE 24
#define MAX_EVENTS 48

static const char *TAG = "lan_server";
static httpd_handle_t server;
static bool discovery_running;
static int64_t retry_at;
// ESP HTTP server calls handlers serially on its task.
static char response[6144];
static logged_sample_t batch[BATCH_SIZE];
static device_event_t events[MAX_EVENTS];

static esp_err_t json(httpd_req_t *req, const char *value)
{
    httpd_resp_set_type(req, "application/json");
    httpd_resp_set_hdr(req, "Cache-Control", "no-store");
    return httpd_resp_sendstr(req, value);
}

static esp_err_t failure(httpd_req_t *req, const char *status, const char *body)
{
    httpd_resp_set_status(req, status);
    return json(req, body);
}

static bool authorized(httpd_req_t *req, bool claim)
{
    char auth[72] = "";
    char owner[65] = "";
    char target[16] = "";
    if (httpd_req_get_hdr_value_str(req, "Authorization", auth, sizeof(auth)) != ESP_OK ||
        httpd_req_get_hdr_value_str(req, LAN_OWNER_HEADER, owner, sizeof(owner)) != ESP_OK ||
        strncmp(auth, "Bearer ", 7) != 0) {
        failure(req, "401 Unauthorized", "{}");
        return false;
    }
    if (claim && (httpd_req_get_hdr_value_str(req, LAN_ID_HEADER, target, sizeof(target)) != ESP_OK ||
                  strcmp(target, lan_device_id()) != 0)) {
        failure(req, "400 Bad Request", "{\"error\":\"id_mismatch\"}");
        return false;
    }
    switch (lan_identity_authorize(auth + 7, owner, claim)) {
    case 200:
        return true;
    case 401:
        failure(req, "401 Unauthorized", "{}");
        break;
    case 403:
        failure(req, "403 Forbidden", "{\"error\":\"claim_required\"}");
        break;
    case 409:
        failure(req, "409 Conflict", "{\"error\":\"already_bound\"}");
        break;
    default:
        failure(req, "503 Service Unavailable", "{}");
        break;
    }
    return false;
}

static bool append(size_t *length, const char *format, ...)
{
    size_t space = sizeof(response) - *length;
    va_list args;
    va_start(args, format);
    int added = vsnprintf(response + *length, space, format, args);
    va_end(args);
    if (added < 0 || (size_t)added >= space) {
        return false;
    }
    *length += (size_t)added;
    return true;
}

static const char *const values_format =
    "{\"pm1\":%u,\"pm25\":%u,\"pm10\":%u,\"temperature\":%.1f,\"humidity\":%.1f}";

static bool append_values(size_t *length, const pms5003t_sample_t *s)
{
    return append(length, values_format, (unsigned)s->pm1, (unsigned)s->pm25, (unsigned)s->pm10,
                  s->temperature_tenths / 10.0, s->humidity_tenths / 10.0);
}

static esp_err_t claim_handler(httpd_req_t *req)
{
    return authorized(req, true) ? json(req, "{\"bound\":true}") : ESP_OK;
}

static esp_err_t snapshot_handler(httpd_req_t *req)
{
    if (!authorized(req, false)) {
        return ESP_OK;
    }
    live_reading_t reading;
    gateway_live_reading(&reading);
    int rssi = 0;
    char ip[16] = "";
    char signal[8];
    collector_network_status(ip, sizeof(ip), &rssi);
    if (rssi >= -127 && rssi < 0) {
        snprintf(signal, sizeof(signal), "%d", rssi);
    } else {
        strcpy(signal, "null");
    }
    size_t n = 0;
    bool ok = append(&n, "{\"v\":1,\"device_id\":\"%s\",\"board\":\"ESP32-C3\","
        "\"firmware\":\"0.4.0\",\"history\":true,\"boot_id\":\"%" PRIu32 "\",\"wifi\":{\"rssi_dbm\":%s},"
        "\"sensors\":[{\"id\":\"uart1\",\"model\":\"PMS5003T\",\"status\":\"%s\"",
        lan_device_id(), event_log_boot(), signal, gateway_sensor_name());
    if (ok && reading.sample_at) {
        uint64_t age = (uint64_t)(esp_timer_get_time() - reading.sample_at) / 1000;
        ok = append(&n, ",\"sample\":{\"seq\":%" PRIu32 ",\"flash_id\":%" PRIu64
                    ",\"utc_seconds\":%" PRIu32 ",\"age_ms\":%" PRIu64 ",\"values\":",
                    reading.sample.uptime, reading.sample.id, reading.sample.utc, age)
            && append_values(&n, &reading.sample.values) && append(&n, "}");
    }
    ok = ok && append(&n, "}]}");
    return ok ? json(req, response) : failure(req, "500 Internal Server Error", "{}");
}

static bool decimal(const char *value, size_t digits)
{
    size_t length = strlen(value);
    return length != 0 && length <= digits && strspn(value, "0123456789") == length;
}

static esp_err_t history_handler(httpd_req_t *req)
{
    if (!authorized(req, false)) {
        return ESP_OK;
    }
    char query[32];
    char cursor[16];
    if (httpd_req_get_url_query_str(req, query, sizeof(query)) != ESP_OK ||
        httpd_query_key_value(query, "after", cursor, sizeof(cursor)) != ESP_OK || !decimal(cursor, 13)) {
        return failure(req, "400 Bad Request", "{}");
    }
    size_t count;
    uint64_t next;
    esp_err_t err = sample_log_read(strtoull(cursor, NULL, 10), batch, BATCH_SIZE, &next, &count);
    if (err != ESP_OK) {
        return failure(req, "503 Service Unavailable", "{}");
    }
    uint32_t boot = event_log_boot();
    uint32_t now = collector_utc_seconds();
    uint32_t uptime = (uint32_t)(esp_timer_get_time() / 1000000);
    size_t n = 0;
    bool ok = append(&n, "{\"next\":%" PRIu64 ",\"samples\":[", next);
    for (size_t i = 0; ok && i < count; ++i) {
        const logged_sample_t *s = &batch[i];
        uint32_t utc = s->utc;
        if (!utc && s->boot == boot && now && uptime >= s->uptime) {
            utc = now - (uptime - s->uptime);
        }
        ok = append(&n, "%s{\"id\":%" PRIu64 ",\"boot\":%" PRIu32 ",\"uptime_seconds\":%" PRIu32
                    ",\"utc_seconds\":%" PRIu32 ",\"values\":", i ? "," : "", s->id,
                    s->boot, s->uptime, utc) && append_values(&n, &s->values) && append(&n, "}");
    }
    return ok && append(&n, "]}") ? json(req, response) : failure(req, "500 Internal Server Error", "{}");
}

static esp_err_t time_handler(httpd_req_t *req)
{
    if (!authorized(req, false)) {
        return ESP_OK;
    }
    char epoch[14];
    if (httpd_req_get_hdr_value_str(req, LAN_TIME_HEADER, epoch, sizeof(epoch)) != ESP_OK || !decimal(epoch, 13) ||
        collector_set_clock(strtoll(epoch, NULL, 10), EVENT_CLOCK_GATEWAY) != ESP_OK) {
        return failure(req, "400 Bad Request", "{}");
    }
    return json(req, "{\"synced\":true}");
}

static esp_err_t diagnostics_handler(httpd_req_t *req)
{
    if (!authorized(req, false)) {
        return ESP_OK;
    }
    size_t count;
    if (event_log_recent(events, MAX_EVENTS, &count) != ESP_OK) {
        return failure(req, "503 Service Unavailable", "{}");
    }
    live_reading_t reading;
    gateway_live_reading(&reading);
    bool frame_valid = reading.frame_at && esp_timer_get_time() - reading.frame_at <= INT64_C(10000000);
    size_t n = 0;
    bool ok = append(&n, "{\"boot\":%" PRIu32 ",\"events\":[", event_log_boot());
    for (size_t i = 0; ok && i < count; ++i) {
        const device_event_t *e = &events[i];
        ok = append(&n, "%s{\"seq\":%" PRIu32 ",\"boot\":%" PRIu32 ",\"uptime_seconds\":%" PRIu32
                    ",\"utc_seconds\":%" PRIu32 ",\"code\":%u,\"detail\":%" PRId32 "}",
                    i ? "," : "", e->sequence, e->boot, e->uptime_seconds, e->utc_seconds,
                    (unsigned)e->code, e->detail);
    }
    ok = ok && append(&n, "],\"frame_hex\":\"");
    for (size_t i = 0; ok && frame_valid && i < sizeof(reading.frame); ++i) {
        ok = append(&n, "%02x", (unsigned)reading.frame[i]);
    }
    return ok && append(&n, "\"}") ? json(req, response) : failure(req, "500 Internal Server Error", "{}");
}

static void discovery_task(void *arg)
{
    int sock = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    struct sockaddr_in addr = {.sin_family = AF_INET, .sin_port = htons(LAN_DISCOVERY_PORT)};
    if (sock < 0 || bind(sock, (struct sockaddr *)&addr, sizeof(addr)) != 0) {
        ESP_LOGW(TAG, "LAN discovery could not start");
        if (sock >= 0) close(sock);
        vTaskDelete(NULL);
        return;
    }
    const char query[] = "ESP_COLLECT_DISCOVER 1";
    char answer[48];
    int answer_len = snprintf(answer, sizeof(answer), "ESP_COLLECT 1 %s %u", lan_device_id(), LAN_PORT);
    for (;;) {
        char input[64];
        struct sockaddr_in peer;
        socklen_t peer_size = sizeof(peer);
        int size = recvfrom(sock, input, sizeof(input), 0, (struct sockaddr *)&peer, &peer_size);
        if (size == sizeof(query) - 1 && memcmp(input, query, sizeof(query) - 1) == 0 &&
            collector_network_has_ip()) {
            sendto(sock, answer, answer_len, 0, (struct sockaddr *)&peer, peer_size);
        } else if (size < 0) {
            vTaskDelay(pdMS_TO_TICKS(100));
        }
    }
}

void lan_server_update(bool ready, int64_t now)
{
    if (!ready || now < retry_at) return;
    const lan_tls_identity_t *cert = lan_identity_tls();
    if (!cert) return;
    if (!server) {
        httpd_ssl_config_t config = HTTPD_SSL_CONFIG_DEFAULT();
        config.port_secure = LAN_PORT;
        config.servercert = cert->cert;
        config.servercert_len = cert->cert_size;
        config.prvtkey_pem = cert->key;
        config.prvtkey_len = cert->key_size;
        config.httpd.max_open_sockets = 3;
        config.httpd.keep_alive_enable = true;
        config.httpd.keep_alive_idle = 15;
        config.httpd.keep_alive_interval = 5;
        config.httpd.keep_alive_count = 2;
        esp_err_t err = httpd_ssl_start(&server, &config);
        if (err != ESP_OK) {
            ESP_LOGW(TAG, "Could not start collector HTTPS: %s", esp_err_to_name(err));
            retry_at = now + INT64_C(30000000);
            return;
        }
        static const httpd_uri_t handlers[] = {
            {.uri="/v1/claim", .method=HTTP_POST, .handler=claim_handler},
            {.uri="/v1/snapshot", .method=HTTP_GET, .handler=snapshot_handler},
            {.uri="/v1/history", .method=HTTP_GET, .handler=history_handler},
            {.uri="/v1/time", .method=HTTP_POST, .handler=time_handler},
            {.uri="/v1/diagnostics", .method=HTTP_GET, .handler=diagnostics_handler},
        };
        for (size_t i = 0; i < sizeof(handlers) / sizeof(handlers[0]); ++i) {
            if (httpd_register_uri_handler(server, &handlers[i]) != ESP_OK) {
                httpd_ssl_stop(server);
                server = NULL;
                retry_at = now + INT64_C(30000000);
                return;
            }
        }
        ESP_LOGI(TAG, "Collector HTTPS listening as %s", lan_device_id());
    }
    if (!discovery_running) {
        discovery_running = xTaskCreate(discovery_task, "discovery", 3072, NULL, 3, NULL) == pdPASS;
        if (!discovery_running) retry_at = now + INT64_C(30000000);
    }
}
