package com.ojun.collectorsetup;

import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Paint;
import android.graphics.Path;
import android.view.View;

import org.json.JSONArray;
import org.json.JSONObject;

import java.text.SimpleDateFormat;
import java.util.ArrayList;
import java.util.Date;
import java.util.Locale;

final class TrendChart extends View {
    private static final int LABEL = 0xff526b62;
    private static final int GRID = 0xffe4ece7;
    private final Paint paint = new Paint(Paint.ANTI_ALIAS_FLAG);
    private final float density;
    private final SimpleDateFormat time = new SimpleDateFormat("HH:mm", Locale.getDefault());
    private final ArrayList<Point> points = new ArrayList<>();
    private JSONArray gaps;
    private AirMetric metric = AirMetric.PM25;
    private long start, end, bucket;
    private double bottom, top, step;

    private static final class Point {
        final long at;
        final double value;
        Point(long at, double value) { this.at = at; this.value = value; }
    }

    TrendChart(Context context) {
        super(context);
        density = getResources().getDisplayMetrics().density;
    }

    void update(AirMetric metric, JSONObject series, JSONArray gaps) {
        this.metric = metric;
        this.gaps = gaps;
        points.clear();
        bottom = metric.min;
        top = metric.max;
        if (series != null) {
            start = series.optLong("from_ms");
            end = series.optLong("to_ms");
            bucket = Math.max(1, series.optLong("bucket_ms"));
            JSONArray rows = series.optJSONArray("series");
            for (int i = 0; rows != null && i < rows.length(); i++) {
                JSONObject row = rows.optJSONObject(i);
                if (row == null) continue;
                long at = row.optLong("at_ms");
                double value = row.optDouble("value");
                if (at + bucket <= start || at > end || !Double.isFinite(value) || Math.abs(value) > 1_000_000) continue;
                points.add(new Point(Math.max(start, at), value));
                bottom = Math.min(bottom, value);
                top = Math.max(top, value);
            }
        }
        step = niceStep((top - bottom) / 5);
        if (bottom < metric.min) bottom = Math.floor(bottom / step) * step;
        if (top > metric.max) top = Math.ceil(top / step) * step;
        setContentDescription(metric.label + "历史趋势，" + points.size() + " 个时间段");
        invalidate();
    }

    boolean hasData() {
        return !points.isEmpty() && start < end;
    }

    private static double niceStep(double ideal) {
        double base = Math.pow(10.0, Math.floor(Math.log10(ideal)));
        for (double scale : new double[]{1, 2, 2.5, 5, 10}) {
            if (base * scale >= ideal) return base * scale;
        }
        return base * 10;
    }

    @Override protected void onDraw(Canvas canvas) {
        super.onDraw(canvas);
        if (!hasData()) return;
        float left = 40 * density, right = getWidth() - 10 * density;
        float yTop = 18 * density, yBottom = getHeight() - 30 * density;
        paint.setColor(0xffe5e8e4);
        for (int i = 0; gaps != null && i < gaps.length(); i++) {
            JSONObject gap = gaps.optJSONObject(i);
            if (gap == null) continue;
            long from = Math.max(start, gap.optLong("from_ms")), to = Math.min(end, gap.optLong("to_ms"));
            if (to > from) {
                float x1 = left + (float)((from-start)/(double)(end-start))*(right-left);
                float x2 = left + (float)((to-start)/(double)(end-start))*(right-left);
                canvas.drawRect(x1, yTop, Math.max(x1+density, x2), yBottom, paint);
            }
        }
        paint.setTextSize(11 * density);
        for (double value = bottom; value <= top + step / 100; value += step) {
            float y = yBottom - (float) ((value - bottom) / (top - bottom)) * (yBottom - yTop);
            paint.setColor(GRID);
            paint.setStrokeWidth(density);
            canvas.drawLine(left, y, right, y, paint);
            paint.setColor(LABEL);
            paint.setTextAlign(Paint.Align.RIGHT);
            String mark = value == Math.rint(value) ? String.format(Locale.getDefault(), "%.0f", value) :
                    String.format(Locale.getDefault(), "%.1f", value);
            canvas.drawText(mark, left - 7 * density, y + 4 * density, paint);
        }
        for (int i = 0; i < 3; ++i) {
            paint.setTextAlign(i == 0 ? Paint.Align.LEFT : i == 1 ? Paint.Align.CENTER : Paint.Align.RIGHT);
            float x = left + (right - left) * i / 2;
            canvas.drawText(time.format(new Date(start + (end - start) * i / 2)),
                    x, yBottom + 19 * density, paint);
        }

        Path line = new Path();
        long previous = Long.MIN_VALUE;
        for (Point point : points) {
            float x = left + (float)((point.at - start) / (double)(end - start)) * (right - left);
            float y = yBottom - (float)((point.value - bottom) / (top - bottom)) * (yBottom - yTop);
            if (previous == Long.MIN_VALUE || point.at - previous > bucket * 3 / 2 ||
                    overlapsGap(previous, point.at)) line.moveTo(x, y);
            else line.lineTo(x, y);
            paint.setColor(metric.color);
            canvas.drawCircle(x, y, 2 * density, paint);
            previous = point.at;
        }
        paint.setStrokeWidth(2 * density);
        paint.setStyle(Paint.Style.STROKE);
        paint.setStrokeJoin(Paint.Join.ROUND);
        canvas.drawPath(line, paint);
        paint.setStyle(Paint.Style.FILL);
    }

    private boolean overlapsGap(long before, long after) {
        for (int i = 0; gaps != null && i < gaps.length(); i++) {
            JSONObject gap = gaps.optJSONObject(i);
            if (gap != null && before < gap.optLong("to_ms") && after > gap.optLong("from_ms")) return true;
        }
        return false;
    }
}
