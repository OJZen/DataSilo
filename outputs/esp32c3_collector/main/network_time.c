#include "network_time.h"

#include <sys/time.h>

#include "esp_log.h"
#include "esp_netif_sntp.h"
#include "esp_sntp.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"

#include "event_log.h"

#define START_RETRY_US INT64_C(30000000)

static const char *TAG = "network_time";
static portMUX_TYPE reply_lock = portMUX_INITIALIZER_UNLOCKED;
static int64_t reply_epoch_ms;
static int64_t reply_received_us;
static bool running;
static int64_t retry_at;

// lwIP calls this hook on its TCP/IP task. Apply the time on the network task.
void sntp_sync_time(struct timeval *tv)
{
    portENTER_CRITICAL(&reply_lock);
    reply_epoch_ms = (int64_t)tv->tv_sec * 1000 + tv->tv_usec / 1000;
    reply_received_us = esp_timer_get_time();
    portEXIT_CRITICAL(&reply_lock);
    sntp_set_sync_status(SNTP_SYNC_STATUS_COMPLETED);
}

static int64_t take_reply(void)
{
    portENTER_CRITICAL(&reply_lock);
    int64_t epoch_ms = reply_epoch_ms;
    if (epoch_ms != 0) {
        epoch_ms += (esp_timer_get_time() - reply_received_us) / 1000;
        reply_epoch_ms = 0;
    }
    portEXIT_CRITICAL(&reply_lock);
    return epoch_ms;
}

void network_time_update(bool has_ip, int64_t now)
{
    if (!has_ip || collector_gateway_clock_recent()) {
        if (running) {
            esp_netif_sntp_deinit();
            running = false;
            take_reply();
        }
        retry_at = 0;
        return;
    }

    if (!running && now >= retry_at) {
        const esp_sntp_config_t config = ESP_NETIF_SNTP_DEFAULT_CONFIG_MULTIPLE(
            3, ESP_SNTP_SERVER_LIST("ntp.aliyun.com", "ntp2.tencent.com", "time.cloudflare.com"));
        esp_err_t err = esp_netif_sntp_init(&config);
        if (err != ESP_OK) {
            ESP_LOGW(TAG, "Could not start SNTP: %s", esp_err_to_name(err));
            retry_at = now + START_RETRY_US;
            return;
        }
        running = true;
    }

    int64_t epoch_ms = take_reply();
    if (epoch_ms && collector_set_clock(epoch_ms, EVENT_CLOCK_SNTP) == ESP_OK) {
        ESP_LOGI(TAG, "Clock synchronized using public SNTP");
    }
}
