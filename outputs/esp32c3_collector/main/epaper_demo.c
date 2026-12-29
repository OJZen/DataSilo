#include "epaper_demo.h"

#include <stdint.h>
#include <string.h>

#include "driver/gpio.h"
#include "driver/spi_master.h"
#include "esp_check.h"
#include "esp_log.h"
#include "esp_rom_sys.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"

#define EPD_SCK  GPIO_NUM_6
#define EPD_MOSI GPIO_NUM_7
#define EPD_CS   GPIO_NUM_10
#define EPD_DC   GPIO_NUM_3
#define EPD_RST  GPIO_NUM_5
#define EPD_BUSY GPIO_NUM_1

enum {
    WIDTH = EPAPER_WIDTH,
    HEIGHT = EPAPER_HEIGHT,
    ROW_BYTES = WIDTH / 8,
    PLANE_BYTES = ROW_BYTES * HEIGHT,
    LAST_ROW = HEIGHT - 1,
};

static const char *TAG = "epaper";

static esp_err_t transfer(spi_device_handle_t spi, bool data, const uint8_t *bytes, size_t length)
{
    spi_transaction_t transaction = { .length = length * 8 };
    if (length <= sizeof(transaction.tx_data)) {
        transaction.flags = SPI_TRANS_USE_TXDATA;
        memcpy(transaction.tx_data, bytes, length);
    } else {
        transaction.tx_buffer = bytes;
    }
    ESP_RETURN_ON_ERROR(gpio_set_level(EPD_DC, data), TAG, "D/C");
    return spi_device_transmit(spi, &transaction);
}

static esp_err_t command(spi_device_handle_t spi, uint8_t reg, const uint8_t *data, size_t length)
{
    esp_err_t err = transfer(spi, false, &reg, 1);
    if (err != ESP_OK || length == 0) {
        return err;
    }
    return transfer(spi, true, data, length);
}

static esp_err_t read_register(spi_device_handle_t spi, uint8_t reg, uint8_t *data, size_t length)
{
    spi_transaction_t request = {
        .flags = SPI_TRANS_USE_TXDATA | SPI_TRANS_CS_KEEP_ACTIVE,
        .length = 8,
        .tx_data = { reg },
    };
    spi_transaction_t response = {
        .rxlength = length * 8,
    };
    if (length <= sizeof(response.rx_data)) {
        response.flags = SPI_TRANS_USE_RXDATA;
    } else {
        response.rx_buffer = data;
    }

    // Hold CS low while SDA turns around and D/C switches to data.
    ESP_RETURN_ON_ERROR(spi_device_acquire_bus(spi, portMAX_DELAY), TAG, "read register bus");
    gpio_set_level(EPD_DC, 0);
    esp_err_t err = spi_device_transmit(spi, &request);
    if (err == ESP_OK) {
        gpio_set_level(EPD_DC, 1);
        err = spi_device_transmit(spi, &response);
    }
    spi_device_release_bus(spi);
    if (err == ESP_OK && (response.flags & SPI_TRANS_USE_RXDATA)) {
        memcpy(data, response.rx_data, length);
    }
    return err;
}

static void log_panel_temperature(spi_device_handle_t spi, const char *stage)
{
    uint8_t status;
    esp_err_t err = read_register(spi, 0x2F, &status, 1);
    if (err != ESP_OK) {
        ESP_LOGW(TAG, "%s: panel status read failed: %s", stage, esp_err_to_name(err));
        return;
    }
    if ((status & 0x07) != 0x01) {
        ESP_LOGW(TAG, "%s: no valid idle SSD1683 status (0x%02x)", stage, status);
        return;
    }

    uint8_t temperature;
    err = read_register(spi, 0x1B, &temperature, sizeof(temperature));
    if (err != ESP_OK) {
        ESP_LOGW(TAG, "%s: temperature read failed: %s", stage, esp_err_to_name(err));
        return;
    }
    if (temperature == 0x7F) {
        ESP_LOGW(TAG, "%s: temperature register has not been updated", stage);
        return;
    }
    ESP_LOGI(TAG, "%s: SSD1683 temperature %d C", stage, (int8_t)temperature);
}

static esp_err_t wait_idle(const char *stage, int64_t timeout_us)
{
    int64_t deadline = esp_timer_get_time() + timeout_us;
    while (gpio_get_level(EPD_BUSY)) {
        if (esp_timer_get_time() >= deadline) {
            ESP_LOGW(TAG, "%s timed out: BUSY stayed high on GPIO%d", stage, EPD_BUSY);
            return ESP_ERR_TIMEOUT;
        }
        vTaskDelay(1);
    }
    return ESP_OK;
}

static esp_err_t set_ram_origin(spi_device_handle_t spi)
{
    const uint8_t x[] = { 0 };
    const uint8_t y[] = { 0, 0 };
    ESP_RETURN_ON_ERROR(command(spi, 0x4E, x, sizeof(x)), TAG, "RAM X counter");
    return command(spi, 0x4F, y, sizeof(y));
}

static esp_err_t panel_init(spi_device_handle_t spi)
{
    // The adapter keeps the panel at 3.3 V. Reset the controller out of deep sleep.
    ESP_RETURN_ON_ERROR(gpio_set_level(EPD_RST, 0), TAG, "assert reset");
    esp_rom_delay_us(10000);
    ESP_RETURN_ON_ERROR(gpio_set_level(EPD_RST, 1), TAG, "release reset");
    vTaskDelay(pdMS_TO_TICKS(20));
    ESP_RETURN_ON_ERROR(wait_idle("Hardware reset", 2000000), TAG, "check panel power and BUSY");
    ESP_RETURN_ON_ERROR(command(spi, 0x12, NULL, 0), TAG, "software reset");
    vTaskDelay(1);
    ESP_RETURN_ON_ERROR(wait_idle("Software reset", 2000000), TAG, "software reset");

    // SSD1683 setup. X and Y both increment from the top left.
    static const struct {
        uint8_t reg;
        uint8_t length;
        uint8_t data[4];
    } init[] = {
        { 0x0C, 4, { 0x8B, 0x9C, 0x96, 0x0F } },           // Booster soft start
        { 0x01, 3, { LAST_ROW & 0xFF, LAST_ROW >> 8, 0 } },  // 300 gates
        { 0x11, 1, { 0x03 } },
        { 0x44, 2, { 0, ROW_BYTES - 1 } },
        { 0x45, 4, { 0, 0, LAST_ROW & 0xFF, LAST_ROW >> 8 } },
        { 0x3C, 1, { 0x01 } },                             // Border uses LUT1
        { 0x18, 1, { 0x80 } },                             // Internal temperature sensor
        { 0x22, 1, { 0xB1 } },                             // Load temperature and OTP waveform
        { 0x20, 0, { 0 } },
    };
    for (size_t i = 0; i < sizeof(init) / sizeof(init[0]); ++i) {
        ESP_RETURN_ON_ERROR(command(spi, init[i].reg, init[i].data, init[i].length),
                            TAG, "initialization command 0x%02x", init[i].reg);
    }
    vTaskDelay(1);
    return wait_idle("Waveform load", 3000000);
}

static esp_err_t write_plane(spi_device_handle_t spi, uint8_t reg, const uint8_t *plane)
{
    ESP_RETURN_ON_ERROR(set_ram_origin(spi), TAG, "reset RAM address");
    return command(spi, reg, plane, PLANE_BYTES);
}

static esp_err_t display_page(spi_device_handle_t spi, const uint8_t *frame)
{
    ESP_RETURN_ON_ERROR(panel_init(spi), TAG, "SSD1683 setup");
    log_panel_temperature(spi, "Waveform load");
    uint8_t otp[11];
    esp_err_t otp_err = read_register(spi, 0x2D, otp, sizeof(otp));
    if (otp_err == ESP_OK) {
        ESP_LOGI(TAG, "OTP waveform version %02X%02X%02X%02X, VCOM code %02X",
                 otp[7], otp[8], otp[9], otp[10], otp[1]);
        ESP_LOG_BUFFER_HEX_LEVEL(TAG, otp, sizeof(otp), ESP_LOG_INFO);
    } else {
        ESP_LOGW(TAG, "OTP display options read failed: %s", esp_err_to_name(otp_err));
    }

    esp_err_t err = write_plane(spi, 0x24, frame);
    if (err == ESP_OK) {
        err = write_plane(spi, 0x26, frame + PLANE_BYTES);
    }
    ESP_RETURN_ON_ERROR(err, TAG, "write display RAM");

    // Reload temperature and the OTP LUT for the three-color update.
    const uint8_t full_update[] = { 0xF7 };
    ESP_RETURN_ON_ERROR(command(spi, 0x22, full_update, sizeof(full_update)), TAG, "full update");
    ESP_RETURN_ON_ERROR(command(spi, 0x20, NULL, 0), TAG, "start refresh");
    const int64_t start = esp_timer_get_time();
    while (!gpio_get_level(EPD_BUSY)) {
        if (esp_timer_get_time() - start >= 500000) {
            ESP_LOGW(TAG, "Full refresh did not start: BUSY stayed low on GPIO%d", EPD_BUSY);
            return ESP_ERR_TIMEOUT;
        }
        vTaskDelay(1);
    }
    ESP_LOGI(TAG, "Full refresh started (0x%02x)", full_update[0]);
    ESP_RETURN_ON_ERROR(wait_idle("Full refresh", 45000000), TAG, "refresh");
    ESP_LOGI(TAG, "Full refresh finished in %lld ms", (long long)((esp_timer_get_time() - start) / 1000));
    log_panel_temperature(spi, "After full refresh");

    const uint8_t sleep[] = { 0x03 };  // Deep sleep mode 2, without RAM retention.
    return command(spi, 0x10, sleep, sizeof(sleep));
}

esp_err_t epaper_refresh(const uint8_t *frame)
{
    const gpio_config_t outputs = {
        .pin_bit_mask = (1ULL << EPD_RST) | (1ULL << EPD_DC),
        .mode = GPIO_MODE_OUTPUT,
    };
    const gpio_config_t busy = {
        .pin_bit_mask = 1ULL << EPD_BUSY,
        .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_ENABLE,
    };
    const spi_bus_config_t bus = {
        .sclk_io_num = EPD_SCK,
        .mosi_io_num = EPD_MOSI,
        .miso_io_num = -1,
        .quadwp_io_num = -1,
        .quadhd_io_num = -1,
        .max_transfer_sz = PLANE_BYTES,
    };
    const spi_device_interface_config_t device = {
        .clock_speed_hz = 2 * 1000 * 1000,
        .mode = 0,
        .spics_io_num = EPD_CS,
        .flags = SPI_DEVICE_HALFDUPLEX | SPI_DEVICE_3WIRE,
        .queue_size = 1,
    };

    ESP_RETURN_ON_ERROR(gpio_set_level(EPD_RST, 1), TAG, "idle reset level");
    ESP_RETURN_ON_ERROR(gpio_config(&outputs), TAG, "output pins");
    ESP_RETURN_ON_ERROR(gpio_config(&busy), TAG, "BUSY input");
    ESP_RETURN_ON_ERROR(spi_bus_initialize(SPI2_HOST, &bus, SPI_DMA_CH_AUTO), TAG, "SPI2");
    spi_device_handle_t spi;
    esp_err_t err = spi_bus_add_device(SPI2_HOST, &device, &spi);
    if (err == ESP_OK) {
        err = display_page(spi, frame);
        spi_bus_remove_device(spi);
    }
    spi_bus_free(SPI2_HOST);
    return err;
}
