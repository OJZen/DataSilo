#include "event_log.h"

#include <stddef.h>
#include <sys/time.h>
#include <time.h>

#include "esp_crc.h"
#include "esp_log.h"
#include "esp_partition.h"
#include "esp_random.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"

#define EVENT_MAGIC UINT32_C(0x31545645)
#define SECTOR_BYTES 4096
#define MIN_UTC INT64_C(1704067200)
#define MAX_UTC INT64_C(4102444800)
#define GATEWAY_CLOCK_VALID_US INT64_C(1800000000)

typedef struct {
    uint32_t magic;
    device_event_t event;
    uint32_t crc;
} record_t;

_Static_assert(sizeof(record_t) == 32 && offsetof(record_t, crc) == 28,
               "Event record layout changed");
#define RECORDS_PER_SECTOR (SECTOR_BYTES / sizeof(record_t))

static const char *TAG = "event_log";
static const esp_partition_t *partition;
static SemaphoreHandle_t journal_lock;
static StaticSemaphore_t lock_buffer;
static portMUX_TYPE clock_lock = portMUX_INITIALIZER_UNLOCKED;
static int64_t last_gateway_sync = -GATEWAY_CLOCK_VALID_US;
static record_t sector_buffer[RECORDS_PER_SECTOR];
static uint32_t boot;
static uint32_t sequence;
static size_t capacity;
static size_t next_index;
static bool ready;

static uint32_t checksum(const record_t *record)
{
    return esp_crc32_le(0, (const uint8_t *)record, offsetof(record_t, crc));
}

static bool valid(const record_t *record)
{
    return record->magic == EVENT_MAGIC && record->crc == checksum(record);
}

static bool erased(const record_t *record)
{
    const uint8_t *bytes = (const uint8_t *)record;
    for (size_t i = 0; i < sizeof(*record); ++i) {
        if (bytes[i] != 0xff) {
            return false;
        }
    }
    return true;
}

uint32_t collector_utc_seconds(void)
{
    time_t now = time(NULL);
    return now >= MIN_UTC && now < MAX_UTC ? (uint32_t)now : 0;
}

bool collector_gateway_clock_recent(void)
{
    portENTER_CRITICAL(&clock_lock);
    bool recent = esp_timer_get_time() - last_gateway_sync < GATEWAY_CLOCK_VALID_US;
    portEXIT_CRITICAL(&clock_lock);
    return recent;
}

esp_err_t collector_set_clock(int64_t epoch_ms, event_code_t source)
{
    if (epoch_ms < MIN_UTC * 1000 || epoch_ms >= MAX_UTC * 1000) {
        return ESP_ERR_INVALID_ARG;
    }
    const struct timeval tv = {
        .tv_sec = (time_t)(epoch_ms / 1000),
        .tv_usec = (suseconds_t)((epoch_ms % 1000) * 1000),
    };
    struct timeval before;
    portENTER_CRITICAL(&clock_lock);
    if (source == EVENT_CLOCK_SNTP &&
        esp_timer_get_time() - last_gateway_sync < GATEWAY_CLOCK_VALID_US) {
        portEXIT_CRITICAL(&clock_lock);
        return ESP_ERR_INVALID_STATE;
    }
    gettimeofday(&before, NULL);
    int result = settimeofday(&tv, NULL);
    if (result == 0 && source == EVENT_CLOCK_GATEWAY) {
        last_gateway_sync = esp_timer_get_time();
    }
    portEXIT_CRITICAL(&clock_lock);
    if (result != 0) {
        return ESP_FAIL;
    }
    int32_t adjustment = before.tv_sec >= MIN_UTC && before.tv_sec < MAX_UTC
                         ? (int32_t)(tv.tv_sec - before.tv_sec) : INT32_MIN;
    event_log_write(source, adjustment);
    return ESP_OK;
}

esp_err_t event_log_init(void)
{
    boot = esp_random() | 1u;
    partition = esp_partition_find_first(ESP_PARTITION_TYPE_DATA, 0x41, "events");
    if (partition == NULL || partition->size < 2 * SECTOR_BYTES || partition->size % SECTOR_BYTES) {
        return ESP_ERR_NOT_FOUND;
    }
    capacity = partition->size / sizeof(record_t);
    size_t newest = capacity;
    uint32_t previous_boot = 0;
    for (size_t start = 0; start < capacity; start += RECORDS_PER_SECTOR) {
        esp_err_t err = esp_partition_read(partition, start * sizeof(record_t),
                                           sector_buffer, sizeof(sector_buffer));
        if (err != ESP_OK) {
            return err;
        }
        for (size_t i = 0; i < RECORDS_PER_SECTOR; ++i) {
            const record_t *record = &sector_buffer[i];
            if (valid(record) && (newest == capacity || (int32_t)(record->event.sequence - sequence) > 0)) {
                newest = start + i;
                sequence = record->event.sequence;
                previous_boot = record->event.boot;
            }
        }
    }
    if (newest != capacity) {
        boot = previous_boot + 1;
        size_t end = (newest / RECORDS_PER_SECTOR + 1) * RECORDS_PER_SECTOR;
        next_index = newest + 1;
        // A loss of power during a write can leave a partially programmed slot.
        while (next_index < end) {
            record_t record;
            esp_err_t err = esp_partition_read(partition, next_index * sizeof(record), &record, sizeof(record));
            if (err != ESP_OK) {
                return err;
            }
            if (erased(&record)) {
                break;
            }
            ++next_index;
        }
        next_index %= capacity;
    } else {
        boot = 1;
    }
    journal_lock = xSemaphoreCreateMutexStatic(&lock_buffer);
    ready = true;
    return ESP_OK;
}

uint32_t event_log_boot(void)
{
    return boot;
}

void event_log_write(event_code_t code, int32_t detail)
{
    if (!ready) {
        return;
    }
    xSemaphoreTake(journal_lock, portMAX_DELAY);
    size_t offset = next_index * sizeof(record_t);
    esp_err_t err = ESP_OK;
    if (next_index % RECORDS_PER_SECTOR == 0) {
        err = esp_partition_erase_range(partition, offset, SECTOR_BYTES);
    }
    if (err == ESP_OK) {
        record_t record = {.magic = EVENT_MAGIC, .event = {
            .sequence = ++sequence, .boot = boot, .code = code, .detail = detail,
            .uptime_seconds = (uint32_t)(esp_timer_get_time() / 1000000),
            .utc_seconds = collector_utc_seconds(),
        }};
        record.crc = checksum(&record);
        // The slot may have been partially written even when the write reports an error.
        next_index = (next_index + 1) % capacity;
        err = esp_partition_write(partition, offset, &record, sizeof(record));
    }
    xSemaphoreGive(journal_lock);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "Event write failed: %s", esp_err_to_name(err));
    }
}

esp_err_t event_log_recent(device_event_t *events, size_t limit, size_t *count)
{
    *count = 0;
    if (!ready) {
        return ESP_ERR_INVALID_STATE;
    }
    xSemaphoreTake(journal_lock, portMAX_DELAY);
    size_t index = next_index;
    size_t loaded = capacity;
    esp_err_t err = ESP_OK;
    for (size_t checked = 0; checked < capacity && *count < limit; ++checked) {
        index = index ? index - 1 : capacity - 1;
        size_t start = index - index % RECORDS_PER_SECTOR;
        if (start != loaded) {
            err = esp_partition_read(partition, start * sizeof(record_t), sector_buffer, sizeof(sector_buffer));
            if (err != ESP_OK) {
                break;
            }
            loaded = start;
        }
        const record_t *record = &sector_buffer[index - start];
        if (valid(record)) {
            events[(*count)++] = record->event;
        }
    }
    xSemaphoreGive(journal_lock);
    return err;
}
