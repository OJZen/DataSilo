#include <stdio.h>

#include "driver/gpio.h"
#include "driver/uart.h"
#include "esp_err.h"
#include "esp_event.h"
#include "esp_netif.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "nvs_flash.h"
#include "pms5003t.h"

#define LED_GPIO GPIO_NUM_8
#define LED_ON_LEVEL 0
#define PMS_UART UART_NUM_1
#define PMS_RX_GPIO GPIO_NUM_4

static void start_wifi(void)
{
    ESP_ERROR_CHECK(nvs_flash_init());
    ESP_ERROR_CHECK(esp_netif_init());
    ESP_ERROR_CHECK(esp_event_loop_create_default());

    wifi_init_config_t config = WIFI_INIT_CONFIG_DEFAULT();
    config.nvs_enable = 0;
    ESP_ERROR_CHECK(esp_wifi_init(&config));
    ESP_ERROR_CHECK(esp_wifi_set_mode(WIFI_MODE_STA));
    ESP_ERROR_CHECK(esp_wifi_start());
}

static void scan_and_print(void)
{
    puts("Scanning 2.4 GHz Wi-Fi...");
    wifi_scan_config_t scan = {
        .show_hidden = true,
        .scan_type = WIFI_SCAN_TYPE_ACTIVE,
    };
    ESP_ERROR_CHECK(esp_wifi_scan_start(&scan, true));

    uint16_t count = 0;
    ESP_ERROR_CHECK(esp_wifi_scan_get_ap_num(&count));
    printf("Found %u access point(s)\n", (unsigned)count);
    puts("RSSI (dBm)  CH  SSID");

    for (uint16_t i = 0; i < count; ++i) {
        wifi_ap_record_t ap;
        esp_err_t result = esp_wifi_scan_get_ap_record(&ap);
        if (result != ESP_OK) {
            esp_wifi_clear_ap_list();
            ESP_ERROR_CHECK(result);
        }

        ap.ssid[sizeof(ap.ssid) - 1] = '\0';
        for (uint8_t *c = ap.ssid; *c != '\0'; ++c) {
            if (*c < 0x20 || *c == 0x7f) {
                *c = '?';
            }
        }
        const char *ssid = ap.ssid[0] ? (const char *)ap.ssid : "<hidden>";
        printf("%10d  %2u  %s\n", (int)ap.rssi, (unsigned)ap.primary, ssid);
    }

    ESP_ERROR_CHECK(esp_wifi_clear_ap_list());
    fflush(stdout);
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
    ESP_ERROR_CHECK(uart_driver_install(PMS_UART, 256, 0, 0, NULL, 0));
    ESP_ERROR_CHECK(uart_param_config(PMS_UART, &uart));
    ESP_ERROR_CHECK(uart_set_pin(PMS_UART, UART_PIN_NO_CHANGE, PMS_RX_GPIO,
                                 UART_PIN_NO_CHANGE, UART_PIN_NO_CHANGE));
    ESP_ERROR_CHECK(gpio_set_pull_mode(PMS_RX_GPIO, GPIO_PULLUP_ONLY));

    const TickType_t warmup = pdMS_TO_TICKS(30000);
    const TickType_t report_interval = pdMS_TO_TICKS(3000);
    const TickType_t missing_timeout = pdMS_TO_TICKS(10000);
    TickType_t last_frame = xTaskGetTickCount();
    TickType_t last_warning = last_frame;
    TickType_t last_report = last_frame;
    TickType_t first_frame = 0;
    bool receiving = false;
    bool warmed_up = false;
    pms5003t_parser_t parser = {0};
    uint8_t bytes[64];

    printf("PMS5003T: waiting on UART1 RX (GPIO%d, 9600 8N1)\n", PMS_RX_GPIO);
    while (true) {
        int count = uart_read_bytes(PMS_UART, bytes, sizeof(bytes), pdMS_TO_TICKS(250));
        ESP_ERROR_CHECK(count < 0 ? ESP_FAIL : ESP_OK);
        TickType_t now = xTaskGetTickCount();

        for (int i = 0; i < count; ++i) {
            pms5003t_sample_t sample;
            if (!pms5003t_push(&parser, bytes[i], &sample)) {
                continue;
            }
            last_frame = now;
            if (!receiving) {
                receiving = true;
                first_frame = now;
                puts("PMS5003T: receiving frames, warming up for 30 seconds");
            }
            if (!warmed_up && now - first_frame >= warmup) {
                warmed_up = true;
            }
            if (!warmed_up || now - last_report < report_interval) {
                continue;
            }

            last_report = now;
            if (sample.error_code != 0) {
                printf("PMS5003T: sensor error 0x%02X\n", (unsigned)sample.error_code);
                continue;
            }
            printf("PMS5003T: PM1.0=%u PM2.5=%u PM10=%u ug/m3 | T=%.1f C | RH=%.1f%%\n",
                   (unsigned)sample.pm1, (unsigned)sample.pm25, (unsigned)sample.pm10,
                   sample.temperature_tenths / 10.0, sample.humidity_tenths / 10.0);
        }

        if (now - last_frame >= missing_timeout && now - last_warning >= missing_timeout) {
            last_warning = now;
            receiving = false;
            warmed_up = false;
            parser.used = 0;
            puts("PMS5003T: no valid frames; check 5V, GND and TXD -> GPIO4");
        }
    }
}

void app_main(void)
{
    ESP_ERROR_CHECK(gpio_set_level(LED_GPIO, !LED_ON_LEVEL));
    ESP_ERROR_CHECK(gpio_set_direction(LED_GPIO, GPIO_MODE_OUTPUT));

    start_wifi();
    scan_and_print();

    ESP_ERROR_CHECK(gpio_set_level(LED_GPIO, LED_ON_LEVEL));
    printf("GPIO8 LED on (level %d)\n", LED_ON_LEVEL);
    fflush(stdout);
    ESP_ERROR_CHECK(esp_wifi_stop());

    monitor_air_quality();
}
