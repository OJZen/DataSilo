package com.ojun.collectorsetup;

import org.json.JSONObject;

import java.util.Locale;

enum AirMetric {
    PM25("pm25", "PM2.5", "µg/m³", 0, 0, 50, 0xff16836c),
    PM10("pm10", "PM10", "µg/m³", 0, 0, 100, 0xff507b58),
    PM1("pm1", "PM1.0", "µg/m³", 0, 0, 50, 0xff4b7580),
    TEMP("temperature", "温度", "°C", 1, 15, 30, 0xffa75327),
    HUMIDITY("humidity", "湿度", "%RH", 1, 0, 100, 0xff366c9b);

    static final int GOOD = 0xff0b684e;
    static final int WARNING = 0xff985b16;
    static final int HIGH = 0xffa2323a;

    final String id, label, unit;
    final int digits, min, max, color;

    AirMetric(String id, String label, String unit, int digits, int min, int max, int color) {
        this.id = id;
        this.label = label;
        this.unit = unit;
        this.digits = digits;
        this.min = min;
        this.max = max;
        this.color = color;
    }

    String amount(double value) {
        return Double.isFinite(value) ? String.format(Locale.getDefault(), "%." + digits + "f", value) : "—";
    }

    Grade grade(JSONObject refs, double value) {
        if (refs == null || !Double.isFinite(value)) return null;
        JSONObject ref = refs.optJSONObject(id);
        if (ref == null) return null;
        String kind = ref.optString("kind");
        double goodMax = ref.optDouble("good_max");
        double warningMax = ref.optDouble("warning_max");
        if (!Double.isFinite(goodMax) || !Double.isFinite(warningMax)) return null;
        if ("upper".equals(kind) && value >= 0) {
            if (value <= goodMax) return new Grade("较低", GOOD);
            return value <= warningMax ? new Grade("偏高", WARNING) : new Grade("明显偏高", HIGH);
        }
        if ("band".equals(kind) && (this != HUMIDITY || value >= 0 && value <= 100)) {
            double goodMin = ref.optDouble("good_min");
            double warningMin = ref.optDouble("warning_min");
            if (!Double.isFinite(goodMin) || !Double.isFinite(warningMin)) return null;
            if (value < warningMin) return new Grade("明显偏低", HIGH);
            if (value > warningMax) return new Grade("明显偏高", HIGH);
            if (value < goodMin) return new Grade("偏低", WARNING);
            if (value > goodMax) return new Grade("偏高", WARNING);
            return new Grade("舒适", GOOD);
        }
        return null;
    }

    static final class Grade {
        final String label;
        final int color;
        Grade(String label, int color) {
            this.label = label;
            this.color = color;
        }
    }
}
