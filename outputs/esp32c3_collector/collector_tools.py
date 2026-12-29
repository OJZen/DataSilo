"""Decode sample or event partitions, or display a fresh BLE setup QR locally."""
import argparse
import binascii
import csv
import json
import struct
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

SECTOR_SIZE = 4096
HEADER = struct.Struct("<8I")
RECORD = struct.Struct("<4HhHI")
MAGIC = 0x534C4F47
VERSIONS = (1, 2)
EVENT_RECORD = struct.Struct("<5IiHHI")
EVENT_MAGIC = 0x31545645
PMS_PAYLOAD = struct.Struct(">10HhHBBH")


def records_from(data):
    if not data or len(data) % SECTOR_SIZE:
        raise ValueError("Input must contain complete 4096-byte flash sectors.")
    sectors = []
    latest = None
    for offset in range(0, len(data), SECTOR_SIZE):
        header = HEADER.unpack_from(data, offset)
        magic, version, generation, *_ = header
        if magic != MAGIC or version not in VERSIONS:
            continue
        if binascii.crc32(data[offset:offset + HEADER.size - 4]) != header[-1]:
            continue
        if latest is None or 0 < (generation - latest) & 0xFFFFFFFF < 0x80000000:
            latest = generation
        sectors.append((offset, header))

    if latest is None:
        return
    sectors.sort(key=lambda entry: (latest - entry[1][2]) & 0xFFFFFFFF, reverse=True)
    for offset, (_, version, generation, boot, uptime, utc, _, _) in sectors:
        first = offset + HEADER.size
        end = offset + SECTOR_SIZE - RECORD.size + 1
        seed = binascii.crc32(struct.pack("<3I", boot, uptime, utc)) if version == 2 else 0
        for pos in range(first, end, RECORD.size):
            elapsed, pm1, pm25, pm10, temp, humidity, crc = RECORD.unpack_from(data, pos)
            payload = data[pos:pos + RECORD.size - 4]
            if version == 2 and elapsed == 0xFFFF:
                if binascii.crc32(payload) == crc:
                    _, boot_low, boot_high, uptime, utc_low, utc_high = struct.unpack("<6H", payload)
                    boot = boot_high << 16 | boot_low
                    utc = utc_high << 16 | utc_low
                    seed = binascii.crc32(struct.pack("<3I", boot, uptime, utc))
                continue
            if binascii.crc32(payload, seed) != crc:
                continue
            timestamp = (
                datetime.fromtimestamp(utc + elapsed, timezone.utc).isoformat() if utc else ""
            )
            yield generation, boot, uptime + elapsed, timestamp, pm1, pm25, pm10, temp / 10, humidity / 10


def decode(args):
    rows = list(records_from(args.dump.read_bytes()))[-args.count:]
    with args.csv.open("w", encoding="utf-8-sig", newline="") as output:
        writer = csv.writer(output)
        writer.writerow(("sector_generation", "boot_id", "uptime_s", "timestamp_utc",
                         "pm1_ug_m3", "pm2_5_ug_m3", "pm10_ug_m3", "temperature_c", "humidity_rh"))
        writer.writerows(rows)
    print(f"{len(rows)} samples written to {args.csv}")


def decode_events(args):
    data = args.dump.read_bytes()
    if not data or len(data) % SECTOR_SIZE:
        raise ValueError("Input must contain complete 4096-byte flash sectors.")
    rows = []
    latest = None
    for offset in range(0, len(data), EVENT_RECORD.size):
        magic, sequence, boot, uptime, utc, detail, code, _, crc = EVENT_RECORD.unpack_from(data, offset)
        if magic != EVENT_MAGIC or binascii.crc32(data[offset:offset + EVENT_RECORD.size - 4]) != crc:
            continue
        if latest is None or 0 < (sequence - latest) & 0xFFFFFFFF < 0x80000000:
            latest = sequence
        timestamp = datetime.fromtimestamp(utc, timezone.utc).isoformat() if utc else ""
        rows.append((sequence, boot, uptime, timestamp, code, detail))
    if rows:
        rows.sort(key=lambda row: (latest - row[0]) & 0xFFFFFFFF, reverse=True)
    with args.csv.open("w", encoding="utf-8-sig", newline="") as output:
        writer = csv.writer(output)
        writer.writerow(("sequence", "boot_id", "uptime_s", "timestamp_utc", "event_code", "detail"))
        writer.writerows(rows)
    print(f"{len(rows)} events written to {args.csv}")


def decode_pms_frame(frame):
    if len(frame) != 32 or frame[:4] != b"\x42\x4d\x00\x1c":
        raise ValueError("Invalid PMS5003T frame header or length")
    fields = PMS_PAYLOAD.unpack_from(frame, 4)
    if fields[-1] != sum(frame[:-2]):
        raise ValueError("Invalid PMS5003T frame checksum")
    return {
        "cf1_ug_m3": fields[:3],
        "ambient_ug_m3": fields[3:6],
        "counts_per_0_1l": fields[6:10],
        "temperature_c": fields[10] / 10,
        "humidity_rh": fields[11] / 10,
        "version": fields[12],
        "error": fields[13],
    }


def capture_pms(args):
    import serial

    prefix = b"COLLECTOR_CTL PMS "
    port = serial.Serial(baudrate=115200, timeout=0.18, write_timeout=2)
    port.port = args.port
    port.dtr = port.rts = False
    port.open()
    last_uptime = -1
    remaining = args.count
    deadline = time.monotonic() + 52  # Includes one 30-second warm-up after a reboot.
    try:
        while remaining and time.monotonic() < deadline:
            port.write(b"COLLECTOR_CTL PMS\n")
            until = time.monotonic() + 1.5
            while time.monotonic() < until:
                line = port.readline().strip()
                if line.startswith(prefix):
                    payload = line[len(prefix):].split()
                    if len(payload) == 2:
                        uptime = int(payload[0])
                        if uptime >= 35000 and uptime != last_uptime:
                            raw = bytes.fromhex(payload[1].decode("ascii"))
                            print(json.dumps({"uptime_ms": uptime, **decode_pms_frame(raw),
                                              "raw_hex": raw.hex()}), flush=True)
                            last_uptime = uptime
                            remaining -= 1
                    break
            if remaining:
                time.sleep(0.4)
    finally:
        port.close()
    if remaining:
        raise SystemExit(f"Only {args.count - remaining} fresh PMS5003T frames received.")


def capture_qr(args):
    import qrcode
    import serial

    deadline = time.monotonic() + 45
    data = bytearray()
    port = serial.Serial(baudrate=115200, timeout=0.25)
    port.port = args.port
    port.dtr = False
    port.rts = False
    print("Listening for the active setup code for up to 45 seconds.",
          file=sys.stderr)
    with_port = False
    try:
        while time.monotonic() < deadline:
            try:
                if not port.is_open:
                    port.open()
                    with_port = True
                data.extend(port.read(port.in_waiting or 1))
            except (OSError, serial.SerialException):
                port.close()
                time.sleep(0.25)
                continue
            while b"\n" in data:
                raw, _, remaining = data.partition(b"\n")
                data = bytearray(remaining)
                prefix = b"PROV_QR "
                if raw.startswith(prefix):
                    payload = raw[len(prefix):].strip().decode("ascii")
                    qr = json.loads(payload)
                    qrcode.make(payload).save(args.png)
                    print(f"Setup QR for {qr['name']} written to {args.png}")
                    return
    finally:
        port.close()
    if not with_port:
        raise SystemExit(f"Could not open serial port {args.port}.")
    raise SystemExit("No setup code received. For a configured device, hold BOOT for 4 s while running and release.")


def main():
    root = argparse.ArgumentParser(description=__doc__)
    subcommands = root.add_subparsers(required=True)

    export = subcommands.add_parser("decode", help="convert a raw samples partition dump into CSV")
    export.add_argument("dump", type=Path)
    export.add_argument("csv", type=Path)
    export.add_argument("--count", type=int, default=43200, help="maximum number of latest samples")
    export.set_defaults(action=decode)

    events = subcommands.add_parser("decode-events", help="convert a raw events partition dump into CSV")
    events.add_argument("dump", type=Path)
    events.add_argument("csv", type=Path)
    events.set_defaults(action=decode_events)

    pms = subcommands.add_parser("raw-pms", help="read live, checksum-valid PMS5003T frames over USB")
    pms.add_argument("--port", default="COM5")
    pms.add_argument("--count", type=int, default=8, help="number of fresh frames")
    pms.set_defaults(action=capture_pms)

    qr = subcommands.add_parser("qr", help="read the current setup code over USB and render it locally")
    qr.add_argument("--port", default="COM5")
    qr.add_argument("--png", type=Path, default=Path("collector_setup.png"))
    qr.set_defaults(action=capture_qr)

    args = root.parse_args()
    if hasattr(args, "count") and args.count < 1:
        root.error("--count must be positive")
    args.action(args)


if __name__ == "__main__":
    main()
