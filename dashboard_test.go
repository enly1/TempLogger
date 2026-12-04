package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func historyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE readings (
		at INTEGER PRIMARY KEY, temperature REAL NOT NULL, humidity INTEGER NOT NULL,
		battery INTEGER NOT NULL, millivolts INTEGER NOT NULL, rssi INTEGER NOT NULL
	);
	CREATE TABLE deleted_readings (at INTEGER PRIMARY KEY);
	CREATE TABLE sensor_readings (
		at INTEGER NOT NULL, device_id TEXT NOT NULL, name TEXT NOT NULL, format TEXT NOT NULL,
		temperature REAL, humidity REAL, battery REAL, millivolts REAL, rssi INTEGER NOT NULL,
		PRIMARY KEY(at, device_id, format)
	);
	CREATE INDEX sensor_readings_at ON sensor_readings(at);
	CREATE INDEX sensor_readings_device_at ON sensor_readings(device_id, at);
	CREATE TABLE sensor_aggregates (
		bucket_ns INTEGER NOT NULL,
		device_id TEXT NOT NULL,
		at INTEGER NOT NULL,
		temperature REAL,
		humidity REAL,
		battery REAL,
		millivolts REAL,
		rssi INTEGER NOT NULL,
		PRIMARY KEY (bucket_ns, device_id, at)
	) WITHOUT ROWID;
	CREATE INDEX sensor_aggregates_bucket_at ON sensor_aggregates(bucket_ns, at);
	CREATE TABLE sensor_aliases (device_id TEXT PRIMARY KEY, alias TEXT NOT NULL)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func insertHistoryRows(t *testing.T, db *sql.DB, count int, at func(int) int64) {
	t.Helper()
	for i := 0; i < count; i++ {
		if _, err := db.Exec(`INSERT INTO readings
			(at, temperature, humidity, battery, millivolts, rssi) VALUES (?, ?, ?, 80, 2900, -60)`,
			at(i), 20+float64(i%7), 50+i%11); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHistoryBetweenRetainsMinimumSamplesUnderOneHour(t *testing.T) {
	db := historyDB(t)
	start := int64(1_700_000_000_000_000_000)
	insertHistoryRows(t, db, 120, func(i int) int64 {
		// Concentrate all readings inside one time bucket so the range sampler
		// would otherwise collapse them to only a few endpoints and extremes.
		return start + int64(i)*int64(time.Millisecond)
	})

	points, err := historyBetween(context.Background(), db, start, start+int64(30*time.Minute), 90*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) < 60 {
		t.Fatalf("got %d readings, want at least 60", len(points))
	}
	for i := 1; i < len(points); i++ {
		if points[i].At <= points[i-1].At {
			t.Fatalf("readings are not ordered at index %d", i)
		}
	}
}

func TestHistoryBetweenDoesNotInventSubHourSamples(t *testing.T) {
	db := historyDB(t)
	start := int64(1_700_000_000_000_000_000)
	insertHistoryRows(t, db, 20, func(i int) int64 {
		return start + int64(i)*int64(time.Millisecond)
	})

	points, err := historyBetween(context.Background(), db, start, start+int64(30*time.Minute), 90*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) == 0 || len(points) > 20 {
		t.Fatalf("got %d readings from 20 existing readings", len(points))
	}
}

func TestHistoryBetweenUsesRequestedBucketResolution(t *testing.T) {
	db := historyDB(t)
	start := int64(1_700_000_000_000_000_000)
	for i := 0; i < 3600; i++ {
		if _, err := db.Exec(`INSERT INTO readings
			(at, temperature, humidity, battery, millivolts, rssi) VALUES (?, 20, 50, 80, 2900, -60)`,
			start+int64(i)*int64(time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	from, to := start, start+int64(2*time.Hour)
	coarse, err := historyBetweenWithBuckets(context.Background(), db, from, to, 90*time.Second, 80)
	if err != nil {
		t.Fatal(err)
	}
	fine, err := historyBetweenWithBuckets(context.Background(), db, from, to, 90*time.Second, 400)
	if err != nil {
		t.Fatal(err)
	}
	if len(fine) <= len(coarse) {
		t.Fatalf("fine request returned %d points; coarse request returned %d", len(fine), len(coarse))
	}
}

func TestHistoryBetweenPreservesBatteryExtremes(t *testing.T) {
	db := historyDB(t)
	window := int64(2 * time.Hour)
	start := (int64(1_700_000_000_000_000_000) / window) * window
	battery := []int{80, 75, 4, 99, 78}
	for i, value := range battery {
		if _, err := db.Exec(`INSERT INTO readings
			(at, temperature, humidity, battery, millivolts, rssi) VALUES (?, 20, 50, ?, 2900, -60)`,
			start+int64(i)*int64(time.Second), value); err != nil {
			t.Fatal(err)
		}
	}

	points, err := historyBetweenWithBuckets(context.Background(), db, start, start+window, 90*time.Second, 1)
	if err != nil {
		t.Fatal(err)
	}
	found := map[int]bool{}
	for _, point := range points {
		found[point.Battery] = true
	}
	if !found[4] || !found[99] {
		t.Fatalf("battery extremes missing from sampled points: %+v", points)
	}
}

func TestDeleteHistoryBetweenDeletesRangeAndSuppressesCSVReimport(t *testing.T) {
	db := historyDB(t)
	start := int64(1_700_000_000_000_000_000)
	insertHistoryRows(t, db, 3, func(i int) int64 {
		return start + int64(i)*int64(time.Second)
	})

	deletedAt := start + int64(time.Second)
	deleted, err := deleteHistoryBetween(context.Background(), db, deletedAt, deletedAt+int64(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 2 {
		t.Fatalf("deleted %d readings, want 2", deleted)
	}

	if _, err := saveReading(context.Background(), db, reading{
		Time: time.Unix(0, deletedAt), Temp: 21, Humidity: 50, Battery: 80, Millivolts: 2900, RSSI: -60,
	}); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRow("SELECT COUNT(*) FROM readings").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("got %d readings after deletion and reimport attempt, want 1", remaining)
	}
}

func insertSensorRows(t *testing.T, db *sql.DB, deviceID string, count int, step time.Duration, start int64) {
	t.Helper()
	for i := 0; i < count; i++ {
		at := start + int64(i)*int64(step)
		if _, err := db.Exec(`INSERT INTO sensor_readings
			(at, device_id, name, format, temperature, humidity, battery, millivolts, rssi)
			VALUES (?, ?, '', 'ATC', ?, ?, 80, 2900, -60)`,
			at, deviceID, 20.0+float64(i%5), 50.0+float64(i%7)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpdateAndRebuildSensorAggregates(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()
	start := (int64(1_700_000_000_000_000_000) / int64(time.Hour)) * int64(time.Hour)
	// Insert 120 readings at 30s intervals (1 hour total).
	insertSensorRows(t, db, "A4C138EA80E1", 120, 30*time.Second, start)

	if err := updateSensorAggregates(ctx, db); err != nil {
		t.Fatal(err)
	}

	var count1m, count1h, rawCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM sensor_aggregates WHERE bucket_ns = ?", int64(time.Minute)).Scan(&count1m); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM sensor_aggregates WHERE bucket_ns = ?", int64(time.Hour)).Scan(&count1h); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM sensor_readings").Scan(&rawCount); err != nil {
		t.Fatal(err)
	}
	if rawCount != 120 {
		t.Fatalf("raw row count = %d, want 120 (raw rows must be preserved)", rawCount)
	}
	if count1m != 60 {
		t.Fatalf("1m aggregate count = %d, want 60", count1m)
	}
	if count1h != 1 {
		t.Fatalf("1h aggregate count = %d, want 1", count1h)
	}

	// Add a new reading in the next hour and verify incremental compaction picks it up.
	insertSensorRows(t, db, "A4C138EA80E1", 1, time.Second, start+int64(time.Hour))
	if err := updateSensorAggregates(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM sensor_aggregates WHERE bucket_ns = ?", int64(time.Hour)).Scan(&count1h); err != nil {
		t.Fatal(err)
	}
	if count1h != 2 {
		t.Fatalf("1h aggregate count after incremental update = %d, want 2", count1h)
	}

	// Verify rebuildSensorAggregates cleanly regenerates from raw rows.
	if err := rebuildSensorAggregates(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM sensor_aggregates WHERE bucket_ns = ?", int64(time.Minute)).Scan(&count1m); err != nil {
		t.Fatal(err)
	}
	if count1m != 61 {
		t.Fatalf("1m aggregate count after rebuild = %d, want 61", count1m)
	}
}

func TestSensorReadingsAggregateRoutingAndGzip(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()
	start := (int64(1_700_000_000_000_000_000) / int64(time.Hour)) * int64(time.Hour)
	// Seed 24 hours of 1-minute readings (1440 rows).
	insertSensorRows(t, db, "A4C138EA80E1", 1440, time.Minute, start)
	if err := rebuildSensorAggregates(ctx, db); err != nil {
		t.Fatal(err)
	}

	var status atomic.Value
	status.Store("History only")
	handler := dashboardHandler(db, 0, &status)

	fromMs := start / int64(time.Millisecond)
	toMs := (start + int64(24*time.Hour)) / int64(time.Millisecond)
	req := httptest.NewRequest(http.MethodGet,
		"/api/sensor-readings?from="+strconvFormat(fromMs)+"&to="+strconvFormat(toMs)+"&buckets=100&mode=smooth&format=compact", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	gz, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	var payload struct {
		Series map[string][][7]any `json:"series"`
	}
	if err := json.NewDecoder(gz).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	pts := payload.Series["A4C138EA80E1"]
	if len(pts) == 0 || len(pts) > 105 {
		t.Fatalf("got %d compact smooth points, want bounded <= 105", len(pts))
	}

	// Verify raw mode on a short 10-minute window returns raw points.
	shortToMs := (start + int64(10*time.Minute)) / int64(time.Millisecond)
	rawReq := httptest.NewRequest(http.MethodGet,
		"/api/sensor-readings?from="+strconvFormat(fromMs)+"&to="+strconvFormat(shortToMs)+"&buckets=100&mode=raw&format=compact", nil)
	rawRec := httptest.NewRecorder()
	handler.ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusOK {
		t.Fatalf("raw status = %d, want 200", rawRec.Code)
	}
	var rawPayload struct {
		Series map[string][][7]any `json:"series"`
	}
	if err := json.NewDecoder(rawRec.Body).Decode(&rawPayload); err != nil {
		t.Fatal(err)
	}
	if len(rawPayload.Series["A4C138EA80E1"]) != 11 {
		t.Fatalf("got %d raw points in 10m window, want 11", len(rawPayload.Series["A4C138EA80E1"]))
	}
}

func TestDeleteSensorHistoryUpdatesAggregates(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()
	start := (int64(1_700_000_000_000_000_000) / int64(time.Hour)) * int64(time.Hour)
	insertSensorRows(t, db, "SENSOR1", 60, time.Minute, start)
	if err := rebuildSensorAggregates(ctx, db); err != nil {
		t.Fatal(err)
	}

	// Delete the first 30 minutes.
	deleted, err := deleteSensorHistoryBetween(ctx, db, start, start+int64(29*time.Minute), []string{"SENSOR1"})
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 30 {
		t.Fatalf("deleted = %d, want 30", deleted)
	}
	var agg1m int
	if err := db.QueryRow("SELECT COUNT(*) FROM sensor_aggregates WHERE bucket_ns = ? AND device_id = 'SENSOR1'", int64(time.Minute)).Scan(&agg1m); err != nil {
		t.Fatal(err)
	}
	if agg1m != 30 {
		t.Fatalf("remaining 1m aggregate rows = %d, want 30", agg1m)
	}
}

func strconvFormat(v int64) string {
	return strconv.FormatInt(v, 10)
}
