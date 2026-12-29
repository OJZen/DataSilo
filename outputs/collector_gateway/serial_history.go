package main

import (
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"
)

const (
	maxHistoryBatch = 24
	minSampleUTC    = 1704067200 // 2024-01-01 UTC
	historyPoll     = 10 * time.Second
)

type flashSample struct {
	id     uint64
	boot   uint32
	uptime uint32
	utc    uint32
	values map[string]float64
}

func parseFlashSample(fields []string) (flashSample, bool) {
	if len(fields) != 9 {
		return flashSample{}, false
	}
	var numbers [9]uint64
	bits := [...]int{40, 32, 32, 32, 16, 16, 16, 0, 16}
	for i, size := range bits {
		if size == 0 {
			continue
		}
		n, err := strconv.ParseUint(fields[i], 10, size)
		if err != nil {
			return flashSample{}, false
		}
		numbers[i] = n
	}
	id := numbers[0]
	if id != 0 && (id < 256 || id&255 >= 254) {
		return flashSample{}, false
	}
	temp, err := strconv.ParseInt(fields[7], 10, 16)
	if err != nil {
		return flashSample{}, false
	}
	return flashSample{
		id: id, boot: uint32(numbers[1]), uptime: uint32(numbers[2]), utc: uint32(numbers[3]),
		values: map[string]float64{
			"pm1": float64(numbers[4]), "pm25": float64(numbers[5]), "pm10": float64(numbers[6]),
			"temperature": float64(temp) / 10, "humidity": float64(numbers[8]) / 10,
		},
	}, true
}

func (s flashSample) origin() string { return "flash/" + strconv.FormatUint(s.id, 10) }

func (s flashSample) reading(now time.Time) reading {
	var at int64
	if s.utc >= minSampleUTC && int64(s.utc) <= now.Add(5*time.Minute).Unix() {
		at = int64(s.utc) * 1000
	}
	return reading{At: at, Sensor: "uart1", Model: "PMS5003T", Values: s.values}
}

type serialHistory struct {
	store      *storage
	device     string
	supported  bool
	loaded     bool
	cursor     uint64
	nextPoll   time.Time
	sentAt     time.Time
	nextCursor uint64
	expected   int
	items      []flashSample
	status     func(string)
}

func (h *serialHistory) enable() {
	if !h.supported {
		h.supported = true
		h.status("checking")
	}
}

func (h *serialHistory) tick(port io.Writer, now time.Time) error {
	if !h.supported || now.Before(h.nextPoll) {
		return nil
	}
	if !h.sentAt.IsZero() {
		log.Printf("采集器 %s 补传响应超时", h.device)
		h.sentAt, h.items = time.Time{}, nil
		h.nextPoll = now.Add(historyPoll)
		h.status("retry")
		return nil
	}
	if !h.loaded {
		cursor, err := h.store.replayCursor(h.device)
		if err != nil {
			log.Printf("读取采集器 %s 的补传游标失败：%v", h.device, err)
			h.nextPoll = now.Add(historyPoll)
			h.status("retry")
			return nil
		}
		h.cursor, h.loaded = cursor, true
	}
	command := fmt.Sprintf(serialControlPrefix+"READ %d %d\n", now.UnixMilli(), h.cursor)
	n, err := io.WriteString(port, command)
	if err == nil && n != len(command) {
		err = io.ErrShortWrite
	}
	h.items, h.expected = nil, -1
	h.sentAt, h.nextPoll = now, now.Add(commandTimeout)
	return err
}

func (h *serialHistory) accept(line string, now time.Time) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return
	}
	if len(fields) == 2 && fields[0] == "HISTORY" && fields[1] == "1" {
		h.enable()
		return
	}
	if h.sentAt.IsZero() {
		return
	}
	switch fields[0] {
	case "HISTORY_BEGIN":
		if len(fields) != 5 || !matchingReply(fields, h.sentAt) {
			return
		}
		nextCursor, err := strconv.ParseUint(fields[2], 10, 40)
		count, countErr := strconv.Atoi(fields[3])
		if fields[4] != "0" || err != nil || nextCursor < h.cursor ||
			countErr != nil || count < 0 || count > maxHistoryBatch {
			h.sentAt, h.items = time.Time{}, nil
			h.nextPoll = now.Add(historyPoll)
			h.status("retry")
			log.Printf("采集器 %s 无法读取补传样本，状态 %s", h.device, fields[4])
			return
		}
		h.nextCursor, h.expected, h.items = nextCursor, count, make([]flashSample, 0, count)
	case "HISTORY_SAMPLE":
		if h.expected < 0 {
			return
		}
		item, ok := parseFlashSample(fields[1:])
		last := h.cursor
		if len(h.items) != 0 {
			last = h.items[len(h.items)-1].id
		}
		if !ok || item.id <= last || item.id > h.nextCursor || len(h.items) >= h.expected {
			h.expected = -1
			return
		}
		h.items = append(h.items, item)
	case "HISTORY_END":
		if len(fields) != 2 || !matchingReply(fields, h.sentAt) {
			return
		}
		h.sentAt, h.nextPoll = time.Time{}, now.Add(historyPoll)
		defer func() { h.expected, h.items = -1, nil }()
		if len(h.items) != h.expected {
			h.status("retry")
			return
		}
		if h.nextCursor == h.cursor {
			h.status("caught_up")
			return
		}
		recovered, err := h.store.saveReplay(h.device, h.nextCursor, h.items, now)
		if err != nil {
			log.Printf("保存采集器 %s 的补传样本失败：%v", h.device, err)
			h.status("retry")
			return
		}
		h.cursor, h.nextPoll = h.nextCursor, now
		if recovered != 0 {
			h.status("recovering")
		}
	}
}
