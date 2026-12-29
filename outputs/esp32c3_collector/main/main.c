#include <inttypes.h>
#include <stdbool.h>
#include <stdio.h>

#include "driver/gpio.h"
#include "driver/uart.h"
#include "esp_log.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "nvs_flash.h"

#include "epaper_ui.h"
#include "event_log.h"
#include "gateway_console.h"
#include "network.h"
#include "pms5003t.h"
#include "sample_log.h"

#define LED_GPIO GPIO_NUM_8
#define LED_BLINK_HALF_PERIOD_US INT64_C(500000)
#define PMS_UART UART_NUM_1
#define PMS_RX_GPIO GPIO_NUM_4
#define SAMPLE_PERIOD_US INT64_C(2000000)
#define SENSOR_WARMUP_US INT64_C(30000000)
#define SENSOR_STALE_US INT64_C(4000000)
#define SENSOR_TIMEOUT_US INT64_C(10000000)

static const char *TAG = "collector";

static void update_status_led(int64_t now, bool sampling)
{
    bool lit = collector_network_has_ip() ? sampling : (now / LED_BLINK_HALF_PERIOD_US) % 2 == 0;
    gpio_set_level(LED_GPIO, lit ? 0 : 1);  // Active-low onboard LED.
}

static void monitor_air_quality(void)
{
    const uart_config_t uart = {
        .baud_rate = 9600,
        .data_bits = UART_DATA_8_BITS,
        .parity = UART_PARITY_DISABLE,
        .stop_bits = UART_STOP_BITS_1,
        .flow_ctrl = UART_HW_FLOWCTRL_DISABLE,
        .source_clk = UART_SCLK_DEFAULT,
    };
    esp_err_t uart_init = uart_driver_install(PMS_UART, 256, 0, 0, NULL, 0);
    if (uart_init == ESP_OK) {
        uart_init = uart_param_config(PMS_UART, &uart);
    }
    if (uart_init == ESP_OK) {
        uart_init = uart_set_pin(PMS_UART, UART_PIN_NO_CHANGE, PMS_RX_GPIO,
                                 UART_PIN_NO_CHANGE, UART_PIN_NO_CHANGE);
    }
    if (uart_init == ESP_OK) {
        uart_init = gpio_set_pull_mode(PMS_RX_GPIO, GPIO_PULLUP_ONLY);
    }
    if (uart_init != ESP_OK) {
        ESP_LOGE(TAG, "PMS5003T UART setup failed: %s", esp_err_to_name(uart_init));
        event_log_write(EVENT_UART_ERROR, uart_init);
        gateway_console_sensor(SENSOR_ERROR);
        for (;;) {
            update_status_led(esp_timer_get_time(), false);
            vTaskDelay(pdMS_TO_TICKS(100));
        }
    }

    int64_t first_frame = -1;
    int64_t last_frame = esp_timer_get_time();
    int64_t next_sample = 0;
    bool sample_logged = false;
    bool fresh_frame = false;
    bool uart_failed = false;
    uint8_t sensor_error = 0;
    esp_err_t storage_error = ESP_OK;
    pms5003t_parser_t parser = {0};
    pms5003t_sample_t latest = {0};
    uint8_t bytes[64];

    ESP_LOGI(TAG, "PMS5003T on UART1 GPIO4; flash sample period 2 seconds");
    while (true) {
        update_status_led(esp_timer_get_time(), sample_logged);
        int count = uart_read_bytes(PMS_UART, bytes, sizeof(bytes), pdMS_TO_TICKS(100));
        if (count < 0) {
            if (!uart_failed) {
                ESP_LOGW(TAG, "UART read failed");
                event_log_write(EVENT_UART_ERROR, count);
                gateway_console_sensor(SENSOR_ERROR);
                uart_failed = true;
                sample_logged = false;
                fresh_frame = false;
                parser.used = 0;
                first_frame = last_frame = -1;
                sensor_error = 0;
            }
            vTaskDelay(pdMS_TO_TICKS(100));
            continue;
        }
        if (uart_failed) {
            event_log_write(EVENT_UART_RECOVERED, 0);
            uart_failed = false;
            gateway_console_sensor(first_frame >= 0 ? SENSOR_WARMING : SENSOR_WAITING);
        }

        int64_t now = esp_timer_get_time();
        if (last_frame >= 0 && now - last_frame >= SENSOR_TIMEOUT_US) {
            ESP_LOGW(TAG, "PMS5003T offline");
            event_log_write(EVENT_SENSOR_OFFLINE, 0);
            gateway_console_sensor(SENSOR_OFFLINE);
            parser.used = 0;
            first_frame = -1;
            last_frame = -1;
            sample_logged = false;
            fresh_frame = false;
            sensor_error = 0;
        }
        for (int i = 0; i < count; ++i) {
            if (pms5003t_push(&parser, bytes[i], &latest)) {
                gateway_console_pms_frame(parser.frame);
                last_frame = now;
                fresh_frame = true;
                if (first_frame < 0) {
                    first_frame = now;
                    next_sample = now + SENSOR_WARMUP_US;
                    ESP_LOGI(TAG, "PMS5003T warming up for 30 seconds");
                    event_log_write(EVENT_SENSOR_WARMING, 0);
                    gateway_console_sensor(SENSOR_WARMING);
                }
            }
        }
        if (first_frame < 0 || now < next_sample) {
            continue;
        }

        // Catch up to the sampling schedule without producing bursts of fabricated readings.
        next_sample += ((now - next_sample) / SAMPLE_PERIOD_US + 1) * SAMPLE_PERIOD_US;
        if (!fresh_frame || now - last_frame >= SENSOR_STALE_US) {
            if (sample_logged && now - last_frame >= SENSOR_STALE_US) {
                sample_logged = false;
                gateway_console_sensor(SENSOR_STALE);
            }
            continue;
        }
        fresh_frame = false;
        if (latest.error_code != 0) {
            if (sensor_error != latest.error_code) {
                ESP_LOGW(TAG, "PMS5003T sensor error 0x%02x", (unsigned)latest.error_code);
                event_log_write(EVENT_SENSOR_ERROR, latest.error_code);
                gateway_console_sensor(SENSOR_ERROR);
                sensor_error = latest.error_code;
                sample_logged = false;
            }
            continue;
        }
        sensor_error = 0;
        logged_sample_t sample = {
            .boot = event_log_boot(),
            .uptime = (uint32_t)(now / INT64_C(1000000)),
            .utc = collector_utc_seconds(),
            .values = latest,
        };
        esp_err_t err = sample_log_append(&sample);
        if (err != ESP_OK) {
            if (storage_error != err) {
                ESP_LOGE(TAG, "Flash sample write failed: %s", esp_err_to_name(err));
                event_log_write(EVENT_SAMPLE_WRITE_FAILED, err);
                storage_error = err;
            }
        } else if (storage_error != ESP_OK) {
            event_log_write(EVENT_SAMPLE_WRITE_RECOVERED, storage_error);
            storage_error = ESP_OK;
        }
        if (!sample_logged) {
            sample_logged = true;
            gateway_console_sensor(SENSOR_ONLINE);
            event_log_write(EVENT_SENSOR_ONLINE, 0);
        }
        gateway_console_sample(&sample);
    }
}

void app_main(void)
{
    ESP_ERROR_CHECK(gpio_set_level(LED_GPIO, 1));
    ESP_ERROR_CHECK(gpio_set_direction(LED_GPIO, GPIO_MODE_OUTPUT));
    esp_err_t events = event_log_init();
    if (events != ESP_OK) {
        ESP_LOGW(TAG, "Event log unavailable: %s", esp_err_to_name(events));
    }
    event_log_write(EVENT_BOOT, esp_reset_reason());
    esp_err_t samples = sample_log_init();
    if (samples != ESP_OK) {
        ESP_LOGE(TAG, "Sample storage unavailable: %s", esp_err_to_name(samples));
        event_log_write(EVENT_BOOT_SAMPLES_FAILED, samples);
    }
    esp_err_t console = gateway_console_start();
    if (console != ESP_OK) {
        ESP_LOGE(TAG, "USB diagnostics unavailable: %s", esp_err_to_name(console));
    }
    esp_err_t nvs = nvs_flash_init();
    if (nvs == ESP_OK) {
        esp_err_t network = collector_network_start();
        if (network != ESP_OK) {
            ESP_LOGE(TAG, "Network setup failed: %s", esp_err_to_name(network));
            event_log_write(EVENT_BOOT_NETWORK_FAILED, network);
        }
    } else {
        ESP_LOGE(TAG, "NVS unavailable: %s", esp_err_to_name(nvs));
        event_log_write(EVENT_BOOT_NVS_FAILED, nvs);
    }
    epaper_ui_start();
    monitor_air_quality();
}
