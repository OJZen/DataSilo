#include "epaper_ui.h"

#include <stdatomic.h>

#include "driver/gpio.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/task.h"
#include "nvs.h"

#include "epaper_demo.h"
#include "epaper_view.h"
#include "gateway_console.h"
#include "network.h"

#define LAYOUT_BUTTON GPIO_NUM_0
#define DEVICE_BUTTON GPIO_NUM_20
#define REFRESH_PERIOD_US INT64_C(300000000)
#define BUTTON_DEBOUNCE_US INT64_C(30000)
#define DEVICE_HOLD_US INT64_C(4000000)
#define LAYOUT_SAVE_DELAY_US INT64_C(750000)

static const char *TAG = "epaper_ui";
static atomic_bool opening_setup;

typedef enum { BUTTON_NONE, BUTTON_SHORT, BUTTON_LONG } button_event_t;

typedef struct {
    gpio_num_t gpio;
    bool raw;
    bool pressed;
    int64_t changed_at;
    int64_t pressed_at;
} button_t;

static button_event_t poll_button(button_t *button, int64_t now)
{
    bool raw = gpio_get_level(button->gpio) == 0;
    if (raw != button->raw) {
        button->raw = raw;
        button->changed_at = now;
    }
    if (raw == button->pressed || now - button->changed_at < BUTTON_DEBOUNCE_US) {
        return BUTTON_NONE;
    }
    button->pressed = raw;
    if (raw) {
        button->pressed_at = now;
        return BUTTON_NONE;
    }
    return now - button->pressed_at >= DEVICE_HOLD_US ? BUTTON_LONG : BUTTON_SHORT;
}

static epaper_page_t load_layout(void)
{
    uint8_t layout = EPAPER_OVERVIEW;
    nvs_handle_t nvs;
    if (nvs_open("screen", NVS_READONLY, &nvs) == ESP_OK) {
        nvs_get_u8(nvs, "layout", &layout);
        nvs_close(nvs);
    }
    return layout <= EPAPER_TREND ? (epaper_page_t)layout : EPAPER_OVERVIEW;
}

static void save_layout(epaper_page_t layout)
{
    nvs_handle_t nvs;
    esp_err_t err = nvs_open("screen", NVS_READWRITE, &nvs);
    if (err == ESP_OK) {
        err = nvs_set_u8(nvs, "layout", layout);
        if (err == ESP_OK) {
            err = nvs_commit(nvs);
        }
        nvs_close(nvs);
    }
    if (err != ESP_OK) {
        ESP_LOGW(TAG, "Could not save layout: %s", esp_err_to_name(err));
    }
}

static void render_task(void *arg)
{
    QueueHandle_t jobs = arg;
    const char *const names[] = {"overview", "large", "trend", "device", "setup"};
    for (;;) {
        epaper_page_t page;
        xQueueReceive(jobs, &page, portMAX_DELAY);
        if (page == EPAPER_START_SETUP) {
            esp_err_t err = collector_network_reopen_setup();
            ESP_LOGW(TAG, "Could not reopen setup: %s", esp_err_to_name(err));
            atomic_store(&opening_setup, false);
            page = EPAPER_DEVICE;
        }
        uint8_t *frame = heap_caps_malloc(2 * EPAPER_PLANE_BYTES, MALLOC_CAP_DMA);
        if (frame == NULL) {
            ESP_LOGE(TAG, "No DMA memory for display");
            continue;
        }
        ESP_LOGI(TAG, "Rendering %s", names[page]);
        epaper_draw_page(frame, page);
        esp_err_t err = epaper_refresh(frame);
        heap_caps_free(frame);
        if (err == ESP_OK) {
            ESP_LOGI(TAG, "Page refreshed; panel asleep");
        } else {
            ESP_LOGW(TAG, "Display refresh failed: %s", esp_err_to_name(err));
        }
    }
}

static void ui_task(void *arg)
{
    QueueHandle_t jobs = arg;
    epaper_page_t layout = load_layout();
    collector_setup_state_t setup = collector_network_setup_state();
    epaper_page_t page = (setup == COLLECTOR_SETUP_IDLE || setup == COLLECTOR_SETUP_SAVED)
        ? layout : EPAPER_SETUP;
    epaper_page_t exit_setup_page = collector_network_setup_had_profiles() ? EPAPER_DEVICE : layout;
    button_t left = {.gpio = LAYOUT_BUTTON};
    button_t right = {.gpio = DEVICE_BUTTON};
    int64_t next_refresh = esp_timer_get_time() + REFRESH_PERIOD_US;
    int64_t save_after = 0;
    bool has_shown_sample = false;
    xQueueOverwrite(jobs, &page);
    for (;;) {
        int64_t now = esp_timer_get_time();
        button_event_t a = poll_button(&left, now);
        button_event_t b = poll_button(&right, now);
        if (atomic_load(&opening_setup)) {
            vTaskDelay(pdMS_TO_TICKS(20));
            continue;
        }
        epaper_page_t previous = page;
        collector_setup_state_t state = collector_network_setup_state();
        bool setup_changed = page == EPAPER_SETUP && setup != state;
        setup = state;
        if (page == EPAPER_SETUP && setup == COLLECTOR_SETUP_SAVED) {
            page = layout;
        }

        bool request_setup = (page == EPAPER_DEVICE && b == BUTTON_LONG) ||
                             (page == EPAPER_SETUP && setup != COLLECTOR_SETUP_ACTIVE &&
                              b == BUTTON_SHORT);
        if (request_setup) {
            if (save_after) {
                save_layout(layout);
                save_after = 0;
            }
            epaper_page_t command = EPAPER_START_SETUP;
            atomic_store(&opening_setup, true);
            xQueueOverwrite(jobs, &command);
        } else if (page <= EPAPER_TREND) {
            if (a == BUTTON_SHORT) {
                layout = (layout + 1) % (EPAPER_TREND + 1);
                save_after = now + LAYOUT_SAVE_DELAY_US;
                page = layout;
            } else if (b == BUTTON_SHORT) {
                page = EPAPER_DEVICE;
            }
        } else if (page == EPAPER_DEVICE && (a == BUTTON_SHORT || b == BUTTON_SHORT)) {
            page = layout;
        } else if (page == EPAPER_SETUP && a == BUTTON_SHORT) {
            collector_network_cancel_setup();
            page = exit_setup_page;
        }

        if (save_after && now >= save_after) {
            save_layout(layout);
            save_after = 0;
        }
        if (!request_setup) {
            bool show_first_sample = false;
            if (page <= EPAPER_TREND && !has_shown_sample) {
                live_reading_t live;
                gateway_live_reading(&live);
                show_first_sample = live.sample_at != 0;
                has_shown_sample = show_first_sample;
            }
            if (page != previous || setup_changed || show_first_sample ||
                (page <= EPAPER_TREND && now >= next_refresh)) {
                xQueueOverwrite(jobs, &page);
                if (page <= EPAPER_TREND) {
                    next_refresh = now + REFRESH_PERIOD_US;
                }
            }
        }
        vTaskDelay(pdMS_TO_TICKS(20));
    }
}

void epaper_ui_start(void)
{
    const gpio_config_t buttons = {
        .pin_bit_mask = (1ULL << LAYOUT_BUTTON) | (1ULL << DEVICE_BUTTON),
        .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_ENABLE,
    };
    esp_err_t err = gpio_config(&buttons);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "Button initialization failed: %s", esp_err_to_name(err));
        return;
    }
    QueueHandle_t jobs = xQueueCreate(1, sizeof(epaper_page_t));
    TaskHandle_t renderer;
    if (jobs == NULL || xTaskCreate(render_task, "epaper_render", 6656, jobs, 2, &renderer) != pdPASS) {
        if (jobs) {
            vQueueDelete(jobs);
        }
        ESP_LOGE(TAG, "Could not start display renderer");
        return;
    }
    if (xTaskCreate(ui_task, "epaper_ui", 3072, jobs, 2, NULL) != pdPASS) {
        vTaskDelete(renderer);
        vQueueDelete(jobs);
        ESP_LOGE(TAG, "Could not start display controls");
    }
}
