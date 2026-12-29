#include "sample_log.h"

#include <stdbool.h>
#include <stddef.h>
#include <string.h>

#include "esp_crc.h"
#include "esp_log.h"
#include "esp_partition.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"

#define SECTOR_SIZE 4096
#define SAMPLE_LOG_MAGIC UINT32_C(0x534c4f47)
#define LEGACY_VERSION 1u
#define SAMPLE_LOG_VERSION 2u
#define ANCHOR_SLOT UINT16_MAX
#define SECTORS_PER_READ 2

typedef struct {
    uint32_t boot;
    uint32_t uptime;
    uint32_t utc;
} sample_anchor_t;

typedef struct {
    uint32_t magic;
    uint32_t version;
    uint32_t generation;
    sample_anchor_t anchor;
    uint32_t reserved;
    uint32_t crc;
} sector_header_t;

typedef struct {
    uint16_t elapsed;
    union {
        struct {
            uint16_t pm1, pm25, pm10;
            int16_t temperature_tenths;
            uint16_t humidity_tenths;
        } sample;
        struct {
            uint16_t boot_low, boot_high;
            uint16_t uptime;
            uint16_t utc_low, utc_high;
        } anchor;
    };
    uint32_t crc;
} sample_record_t;

_Static_assert(sizeof(sector_header_t) == 32, "Flash header layout changed");
_Static_assert(sizeof(sample_record_t) == 16 && offsetof(sample_record_t, crc) == 12,
               "Flash record layout changed");
#define SLOTS_PER_SECTOR ((SECTOR_SIZE - sizeof(sector_header_t)) / sizeof(sample_record_t))

typedef struct {
    sector_header_t header;
    sample_record_t slots[SLOTS_PER_SECTOR];
} sample_sector_t;

static const char *TAG = "sample_log";
static StaticSemaphore_t lock_buffer;
static SemaphoreHandle_t journal_lock;
static sample_sector_t read_buffer;

static struct {
    const esp_partition_t *partition;
    sector_header_t header;
    sample_anchor_t anchor;
    uint32_t first_replay_generation;
    size_t sector_count;
    size_t sector;
    size_t next_slot;
    bool found_header;
    bool active;
} journal;

static uint32_t slot_crc(const sample_record_t *record, const sample_anchor_t *anchor)
{
    uint32_t seed = anchor ? esp_crc32_le(0, (const uint8_t *)anchor, sizeof(*anchor)) : 0;
    return esp_crc32_le(seed, (const uint8_t *)record, offsetof(sample_record_t, crc));
}

static bool valid_header(const sector_header_t *header)
{
    return header->magic == SAMPLE_LOG_MAGIC && header->generation != 0 &&
           (header->version == SAMPLE_LOG_VERSION || header->version == LEGACY_VERSION) &&
           header->crc == esp_crc32_le(0, (const uint8_t *)header,
                                       offsetof(sector_header_t, crc));
}

static bool erased(const sample_record_t *record)
{
    const uint8_t *bytes = (const uint8_t *)record;
    for (size_t i = 0; i < sizeof(*record); ++i) {
        if (bytes[i] != UINT8_MAX) {
            return false;
        }
    }
    return true;
}

static void read_anchor(const sample_record_t *record, sample_anchor_t *anchor)
{
    if (record->crc == slot_crc(record, NULL)) {
        *anchor = (sample_anchor_t){
            .boot = (uint32_t)record->anchor.boot_high << 16 | record->anchor.boot_low,
            .uptime = record->anchor.uptime,
            .utc = (uint32_t)record->anchor.utc_high << 16 | record->anchor.utc_low,
        };
    }
}

esp_err_t sample_log_init(void)
{
    journal.partition = esp_partition_find_first(ESP_PARTITION_TYPE_DATA, 0x40, "samples");
    if (journal.partition == NULL || journal.partition->size % SECTOR_SIZE != 0) {
        return ESP_ERR_NOT_FOUND;
    }
    journal.sector_count = journal.partition->size / SECTOR_SIZE;
    if (journal.sector_count < 2) {
        return ESP_ERR_INVALID_SIZE;
    }
    for (size_t sector = 0; sector < journal.sector_count; ++sector) {
        sector_header_t header;
        esp_err_t err = esp_partition_read(journal.partition, sector * SECTOR_SIZE,
                                           &header, sizeof(header));
        if (err != ESP_OK) {
            return err;
        }
        if (!valid_header(&header)) {
            continue;
        }
        if (header.version == SAMPLE_LOG_VERSION &&
            (!journal.first_replay_generation || header.generation < journal.first_replay_generation)) {
            journal.first_replay_generation = header.generation;
        }
        if (!journal.found_header || header.generation > journal.header.generation) {
            journal.found_header = true;
            journal.header = header;
            journal.sector = sector;
        }
    }
    if (journal.found_header && journal.header.version == SAMPLE_LOG_VERSION) {
        esp_err_t err = esp_partition_read(journal.partition, journal.sector * SECTOR_SIZE,
                                           &read_buffer, sizeof(read_buffer));
        if (err != ESP_OK) {
            return err;
        }
        journal.anchor = journal.header.anchor;
        for (size_t slot = 0; slot < SLOTS_PER_SECTOR; ++slot) {
            const sample_record_t *record = &read_buffer.slots[slot];
            if (!erased(record)) {
                journal.next_slot = slot + 1;
                if (record->elapsed == ANCHOR_SLOT) {
                    read_anchor(record, &journal.anchor);
                }
            }
        }
        journal.active = true;
    }
    journal_lock = xSemaphoreCreateMutexStatic(&lock_buffer);
    ESP_LOGI(TAG, "bytes=%u sectors=%u slots=%u recovered_generation=%lu",
             (unsigned)journal.partition->size, (unsigned)journal.sector_count,
             (unsigned)(journal.sector_count * SLOTS_PER_SECTOR),
             (unsigned long)journal.header.generation);
    return ESP_OK;
}

static esp_err_t open_sector(const sample_anchor_t *anchor)
{
    if (journal.header.generation == UINT32_MAX) {
        return ESP_ERR_INVALID_STATE;
    }
    size_t sector = journal.found_header ? (journal.sector + 1) % journal.sector_count : 0;
    sector_header_t header = {
        .magic = SAMPLE_LOG_MAGIC,
        .version = SAMPLE_LOG_VERSION,
        .generation = journal.header.generation + 1,
        .anchor = *anchor,
    };
    header.crc = esp_crc32_le(0, (const uint8_t *)&header, offsetof(sector_header_t, crc));

    esp_err_t err = esp_partition_erase_range(journal.partition, sector * SECTOR_SIZE, SECTOR_SIZE);
    if (err != ESP_OK) {
        return err;
    }
    err = esp_partition_write(journal.partition, sector * SECTOR_SIZE, &header, sizeof(header));
    if (err != ESP_OK) {
        return err;
    }
    journal.header = header;
    journal.anchor = *anchor;
    if (!journal.first_replay_generation) {
        journal.first_replay_generation = header.generation;
    }
    journal.sector = sector;
    journal.next_slot = 0;
    journal.found_header = true;
    journal.active = true;
    return ESP_OK;
}

static esp_err_t write_slot(const sample_record_t *record)
{
    size_t offset = journal.sector * SECTOR_SIZE + sizeof(sector_header_t) +
                    journal.next_slot++ * sizeof(*record);
    // A failed write may still program some bits. Skip this slot on the next append.
    esp_err_t err = esp_partition_write(journal.partition, offset, record, sizeof(*record));
    if (err != ESP_OK) {
        sample_record_t stored;
        if (esp_partition_read(journal.partition, offset, &stored, sizeof(stored)) == ESP_OK &&
            memcmp(&stored, record, sizeof(stored)) == 0) {
            return ESP_OK;
        }
    }
    return err;
}

static esp_err_t write_anchor(const sample_anchor_t *anchor)
{
    sample_record_t record = {
        .elapsed = ANCHOR_SLOT,
        .anchor = {
            .boot_low = (uint16_t)anchor->boot,
            .boot_high = (uint16_t)(anchor->boot >> 16),
            .uptime = (uint16_t)anchor->uptime,
            .utc_low = (uint16_t)anchor->utc,
            .utc_high = (uint16_t)(anchor->utc >> 16),
        },
    };
    record.crc = slot_crc(&record, NULL);
    esp_err_t err = write_slot(&record);
    if (err == ESP_OK) {
        journal.anchor = *anchor;
    } else {
        // The flash could contain a complete anchor even if the write reported failure.
        journal.active = false;
    }
    return err;
}

static esp_err_t append_locked(const logged_sample_t *sample, uint64_t *id)
{
    const sample_anchor_t anchor = {sample->boot, sample->uptime, sample->utc};
    uint32_t elapsed = anchor.uptime - journal.anchor.uptime;
    int64_t clock_step = (int64_t)anchor.utc - journal.anchor.utc - elapsed;
    bool new_anchor = anchor.boot != journal.anchor.boot || elapsed >= ANCHOR_SLOT ||
                      (anchor.utc == 0) != (journal.anchor.utc == 0) ||
                      (anchor.utc != 0 && (clock_step < -1 || clock_step > 1));
    if (!journal.active || journal.next_slot == SLOTS_PER_SECTOR ||
        (new_anchor && (journal.next_slot + 1 == SLOTS_PER_SECTOR || anchor.uptime > UINT16_MAX))) {
        esp_err_t err = open_sector(&anchor);
        if (err != ESP_OK) {
            return err;
        }
        elapsed = 0;
    } else if (new_anchor) {
        esp_err_t err = write_anchor(&anchor);
        if (err != ESP_OK) {
            return err;
        }
        elapsed = 0;
    }

    sample_record_t record = {
        .elapsed = (uint16_t)elapsed,
        .sample = {
            .pm1 = sample->values.pm1,
            .pm25 = sample->values.pm25,
            .pm10 = sample->values.pm10,
            .temperature_tenths = sample->values.temperature_tenths,
            .humidity_tenths = sample->values.humidity_tenths,
        },
    };
    record.crc = slot_crc(&record, &journal.anchor);
    uint64_t sample_id = ((uint64_t)journal.header.generation << 8) | journal.next_slot;
    esp_err_t err = write_slot(&record);
    if (err == ESP_OK) {
        *id = sample_id;
    }
    return err;
}

esp_err_t sample_log_append(logged_sample_t *sample)
{
    sample->id = 0;
    if (journal_lock == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    xSemaphoreTake(journal_lock, portMAX_DELAY);
    esp_err_t err = append_locked(sample, &sample->id);
    xSemaphoreGive(journal_lock);
    return err;
}

static esp_err_t read_locked(uint64_t after, logged_sample_t *out, size_t limit,
                             uint64_t *next, size_t *count)
{
    if (!journal.first_replay_generation) {
        return ESP_OK;
    }
    uint32_t newest = journal.header.generation;
    uint32_t oldest = newest > journal.sector_count ? newest - journal.sector_count + 1 : 1;
    if (oldest < journal.first_replay_generation) {
        oldest = journal.first_replay_generation;
    }
    uint64_t start = (after >> 8) + ((after & UINT8_MAX) == UINT8_MAX);
    if (start > newest) {
        return ESP_OK;
    }
    uint32_t generation = start < oldest ? oldest : (uint32_t)start;
    for (unsigned scanned = 0; scanned < SECTORS_PER_READ && generation <= newest; ++scanned) {
        size_t sector = (journal.sector + journal.sector_count - (newest - generation)) %
                        journal.sector_count;
        esp_err_t err = esp_partition_read(journal.partition, sector * SECTOR_SIZE,
                                           &read_buffer, sizeof(read_buffer));
        if (err != ESP_OK) {
            return err;
        }
        if (!valid_header(&read_buffer.header) || read_buffer.header.generation != generation ||
            read_buffer.header.version != SAMPLE_LOG_VERSION) {
            *next = ((uint64_t)generation << 8) | UINT8_MAX;
        } else {
            sample_anchor_t anchor = read_buffer.header.anchor;
            size_t end = generation == newest ? journal.next_slot : SLOTS_PER_SECTOR;
            for (size_t slot = 0; slot < end; ++slot) {
                const sample_record_t *record = &read_buffer.slots[slot];
                uint64_t id = ((uint64_t)generation << 8) | slot;
                if (record->elapsed == ANCHOR_SLOT) {
                    read_anchor(record, &anchor);
                }
                if (id <= after) {
                    continue;
                }
                if (record->elapsed == ANCHOR_SLOT || erased(record) ||
                    record->crc != slot_crc(record, &anchor)) {
                    continue;
                }
                *next = id;
                out[*count] = (logged_sample_t){
                    .id = id,
                    .boot = anchor.boot,
                    .uptime = anchor.uptime + record->elapsed,
                    .utc = anchor.utc ? anchor.utc + record->elapsed : 0,
                    .values = {
                        .pm1 = record->sample.pm1,
                        .pm25 = record->sample.pm25,
                        .pm10 = record->sample.pm10,
                        .temperature_tenths = record->sample.temperature_tenths,
                        .humidity_tenths = record->sample.humidity_tenths,
                    },
                };
                if (++*count == limit) {
                    return ESP_OK;
                }
            }
        }
        if (generation == newest) {
            break;
        }
        // Slots 254 and 255 are reserved for the cursor after a completed sector.
        *next = ((uint64_t)generation << 8) | UINT8_MAX;
        ++generation;
    }
    return ESP_OK;
}

uint64_t sample_log_recent_cursor(size_t sectors)
{
    if (journal_lock == NULL) {
        return 0;
    }
    xSemaphoreTake(journal_lock, portMAX_DELAY);
    uint64_t generation = journal.header.generation;
    xSemaphoreGive(journal_lock);
    return generation > sectors ? ((generation - sectors) << 8) | UINT8_MAX : 0;
}

esp_err_t sample_log_read(uint64_t after, logged_sample_t *out, size_t limit,
                          uint64_t *next, size_t *count)
{
    *count = 0;
    *next = after;
    if (journal_lock == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    if (!limit || after > (UINT64_C(1) << 40) - 1) {
        return ESP_ERR_INVALID_ARG;
    }
    xSemaphoreTake(journal_lock, portMAX_DELAY);
    esp_err_t err = read_locked(after, out, limit, next, count);
    xSemaphoreGive(journal_lock);
    return err;
}
