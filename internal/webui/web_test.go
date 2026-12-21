package webui

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mlipscombe/boiler-mate/nbe"
)

type readOnlyFixture struct{}

func (readOnlyFixture) Get(_ context.Context, function nbe.Function, path string) (*nbe.NBEResponse, error) {
	switch function {
	case nbe.GetSetupFunction:
		payload := map[string]any{"temp": int64(60)}
		switch path {
		case "alarm.*", "alarm.output":
			payload = map[string]any{"output": int64(0)}
		case "hopper.*":
			payload = map[string]any{"trip2": int64(0), "fixed_counter": int64(0)}
		case "hopper.trip2":
			payload = map[string]any{"trip2": int64(0)}
		case "misc.expansion_module":
			payload = map[string]any{"expansion_module": int64(0)}
		}
		return &nbe.NBEResponse{Payload: payload}, nil
	case nbe.GetSetupRangeFunction:
		key, maximum, defaultValue := "temp", int64(85), int64(60)
		switch {
		case strings.HasPrefix(path, "alarm."):
			key, maximum, defaultValue = "output", 20, 0
		case strings.HasPrefix(path, "hopper."):
			key, maximum, defaultValue = "trip2", 0, 0
		}
		record := map[string]any{"min": int64(0), "max": maximum, "default": defaultValue, "decimals": int64(0)}
		payload := map[string]any{key: record}
		if path == "hopper.*" {
			payload["fixed_counter"] = record
		}
		return &nbe.NBEResponse{Payload: payload}, nil
	case nbe.GetConsumptionDataFunction:
		return &nbe.NBEResponse{Payload: map[string]any{path: "0.0,1.2,2.3"}}, nil
	default:
		return nil, fmt.Errorf("unsupported fixture request %d", function)
	}
}

func TestControllerAPIReadOnlyChecks(t *testing.T) {
	write := func(_ context.Context, _ string, _ []byte) error {
		t.Fatal("the read-only verification attempted to write a controller setting")
		return nil
	}
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{Write: write})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	ui.Observe(t.Context(), "operating_data", map[string]any{"boiler_temp": nbe.RoundedFloat(42.5), "dhw_temp": nbe.RoundedFloat(999.9)})
	ui.Observe(t.Context(), "misc", map[string]any{"xtea_key": "LOCAL_TEST_SECRET"})
	ui.Observe(t.Context(), "pump", map[string]any{"output": int64(5)})
	handler := ui.Handler()
	for _, tc := range []struct {
		method, path, body string
		crossSite, header  bool
		want               int
	}{
		{"GET", "/api/status", "", false, false, 200},
		{"GET", "/api/settings/boiler", "", false, false, 200},
		{"GET", "/api/settings/alarm", "", false, false, 200},
		{"GET", "/api/settings/hopper", "", false, false, 200},
		{"GET", "/api/consumption?period=days", "", false, false, 200},
		{"PUT", "/api/settings/boiler/temp", `{"current":"60","value":"77"}`, false, false, 403},
		{"PUT", "/api/settings/boiler/temp", `{"current":"60","value":"78"}`, true, true, 403},
		{"PUT", "/api/settings/boiler/temp", `{"current":"59","value":"77"}`, false, true, 409},
		{"PUT", "/api/settings/boiler/temp", `{"current":"60","value":"900"}`, false, true, 422},
		{"PUT", "/api/settings/boiler/temp", `{"current":"60","value":"60"}`, false, true, 204},
		{"PUT", "/api/settings/alarm/output", `{"current":"0","value":"4"}`, false, true, 422},
		{"PUT", "/api/settings/alarm/output", `{"current":"0","value":"14"}`, false, true, 422},
		{"PUT", "/api/settings/hopper/trip2", `{"current":"0","value":"30001"}`, false, true, 422},
		{"POST", "/api/power", `{"action":"anything else"}`, false, true, 400},
		{"POST", "/api/power", `{"action":"start","current":"OFF"}`, false, true, 409},
	} {
		t.Run(tc.method+tc.path+tc.body, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.crossSite {
				request.Header.Set("Sec-Fetch-Site", "cross-site")
			}
			if tc.header {
				request.Header.Set("X-Boiler-Mate", "1")
			}
			if tc.body != "" {
				request.Header.Set("Content-Type", "application/json")
			}
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, request)
			if result.Code != tc.want || strings.Contains(result.Body.String(), "LOCAL_TEST_SECRET") {
				t.Fatalf("status %d body %s, want %d", result.Code, result.Body.String(), tc.want)
			}
			if tc.path == "/api/status" && !strings.Contains(result.Body.String(), `"control":true`) {
				t.Fatalf("controller writes were disabled: %s", result.Body.String())
			}
			if tc.path == "/api/settings/boiler" {
				var data []field
				if err := json.Unmarshal(result.Body.Bytes(), &data); err != nil || len(data) != 1 || data[0].Range == nil {
					t.Fatalf("missing setting metadata: %+v, %v", data, err)
				}
			}
			if tc.path == "/api/settings/alarm" {
				var data []field
				if err := json.Unmarshal(result.Body.Bytes(), &data); err != nil || len(data) != 1 {
					t.Fatalf("missing alarm settings: %+v, %v", data, err)
				}
				options := data[0].Options
				if len(options) != 10 || options[1] != (settingOption{Value: "5", Label: "Output L5 (Output pump)"}) || options[9].Value != "13" {
					t.Fatalf("incorrect alarm relay options: %+v", options)
				}
			}
			if tc.path == "/api/settings/hopper" {
				var data []field
				if err := json.Unmarshal(result.Body.Bytes(), &data); err != nil || len(data) != 2 || !data[0].Fixed || data[0].Range != nil ||
					data[1].Key != "trip2" || data[1].Fixed || data[1].Range == nil || data[1].Range.Max != 30000 {
					t.Fatalf("expected only Trip 2 to use the fallback range: %+v, %v", data, err)
				}
			}
		})
	}
	from, to := time.Now().Add(-time.Hour).Unix(), time.Now().Unix()
	points, err := ui.store.history(t.Context(), "operating_data.boiler_temp", from, to)
	if err != nil || len(points) != 1 || points[0].Value != 42.5 {
		t.Fatalf("stored history = %v, %v", points, err)
	}
	points, err = ui.store.history(t.Context(), "operating_data.dhw_temp", from, to)
	if err != nil || len(points) != 0 {
		t.Fatalf("disconnected sensor was recorded: %v, %v", points, err)
	}
}

func TestPerformanceHistoryAlignsReadingsAndShowsOffTargets(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	now := time.Now().Truncate(time.Minute)
	first := now.Add(-5 * time.Minute)
	for _, sample := range []struct {
		at     time.Time
		prefix string
		values map[string]any
	}{
		{now.Add(-25 * time.Hour), "operating_data", map[string]any{"boiler_temp": int64(57), "oxygen": int64(7), "oxygen_ref": int64(10)}},
		{first, "operating_data", map[string]any{"boiler_temp": int64(64), "boiler_ref": int64(68), "oxygen": int64(8), "oxygen_ref": int64(10), "state": int64(5)}},
		{first, "advanced_data", map[string]any{"o2_setpoint": int64(12)}},
		{first.Add(time.Minute), "operating_data", map[string]any{"boiler_temp": int64(63), "boiler_ref": int64(68), "oxygen": int64(15), "oxygen_ref": int64(10), "state": int64(nbe.PowerStateOff)}},
		{first.Add(2 * time.Minute), "operating_data", map[string]any{"oxygen": int64(17), "oxygen_ref": int64(0), "state": int64(5)}},
		{first.Add(2 * time.Minute), "advanced_data", map[string]any{"o2_setpoint": int64(12)}},
		{first.Add(3 * time.Minute), "operating_data", map[string]any{"oxygen": int64(9), "state": int64(5)}},
		{first.Add(3 * time.Minute), "advanced_data", map[string]any{"o2_setpoint": int64(12)}},
		{first.Add(4 * time.Minute), "operating_data", map[string]any{"oxygen": int64(19), "state": int64(nbe.PowerStateOff)}},
	} {
		if err := ui.store.record(t.Context(), sample.prefix, sample.at, sample.values); err != nil {
			t.Fatal(err)
		}
	}
	handler := ui.Handler()
	read := func(path string) map[string][]point {
		t.Helper()
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
		var series map[string][]point
		if err := json.Unmarshal(result.Body.Bytes(), &series); err != nil || result.Code != http.StatusOK {
			t.Fatalf("%s status %d: %s, %v", path, result.Code, result.Body, err)
		}
		return series
	}
	series := read("/api/history/performance")
	temperature := []point{{first.Unix(), 64}, {first.Add(time.Minute).Unix(), 63}}
	temperatureTarget := []point{{first.Unix(), 68}, {first.Add(time.Minute).Unix(), 68}}
	actual := []point{
		{first.Unix(), 8}, {first.Add(time.Minute).Unix(), 15},
		{first.Add(2 * time.Minute).Unix(), 17}, {first.Add(3 * time.Minute).Unix(), 9},
		{first.Add(4 * time.Minute).Unix(), 19},
	}
	target := []point{
		{first.Unix(), 10}, {first.Add(time.Minute).Unix(), 0}, {first.Add(2 * time.Minute).Unix(), 0},
		{first.Add(3 * time.Minute).Unix(), 12}, {first.Add(4 * time.Minute).Unix(), 0},
	}
	if !slices.Equal(series["operating_data.boiler_temp"], temperature) ||
		!slices.Equal(series["operating_data.boiler_ref"], temperatureTarget) ||
		!slices.Equal(series["operating_data.oxygen"], actual) ||
		!slices.Equal(series["operating_data.oxygen_ref"], target) {
		t.Fatalf("unexpected performance history: %v", series)
	}
	legacy := read("/api/history/combustion")
	legacyTarget := []point{{first.Unix(), 10}, {first.Add(3 * time.Minute).Unix(), 12}}
	if len(legacy) != 2 || !slices.Equal(legacy["operating_data.oxygen"], actual) || !slices.Equal(legacy["operating_data.oxygen_ref"], legacyTarget) {
		t.Fatalf("unexpected combustion history: %v", legacy)
	}
	older := now.Add(-26 * time.Hour).Truncate(5 * time.Minute)
	if err := ui.store.record(t.Context(), "operating_data", older, map[string]any{"boiler_temp": int64(60), "oxygen_ref": int64(12)}); err != nil {
		t.Fatal(err)
	}
	if err := ui.store.record(t.Context(), "operating_data", older.Add(time.Minute), map[string]any{
		"boiler_temp": int64(66), "oxygen_ref": int64(12), "state": int64(nbe.PowerStateOff),
	}); err != nil {
		t.Fatal(err)
	}
	week := read("/api/history/performance?hours=168")
	weeklyTemp, weeklyTarget := week["operating_data.boiler_temp"], week["operating_data.oxygen_ref"]
	if len(weeklyTemp) == 0 || len(weeklyTarget) == 0 ||
		weeklyTemp[0] != (point{older.Unix(), 63}) || weeklyTarget[0] != (point{older.Unix(), 6}) {
		t.Fatalf("weekly history did not aggregate the older firing and off readings: %v", week)
	}
	if err := ui.store.record(t.Context(), "operating_data", now.Add(-2*time.Hour), map[string]any{"boiler_temp": int64(52)}); err != nil {
		t.Fatal(err)
	}
	if hour := read("/api/history/performance?hours=1"); !slices.Equal(hour["operating_data.boiler_temp"], temperature) {
		t.Fatalf("one-hour history included older readings: %v", hour)
	}
	for _, hours := range []string{"0", "169", "invalid"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/history/performance?hours="+hours, nil))
		if response.Code != http.StatusBadRequest {
			t.Errorf("history for hours=%s returned %d, want 400", hours, response.Code)
		}
	}
}

func TestOutdoorWeatherFahrenheitOnlyConvertsWeatherFeed(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{OutdoorWeatherFahrenheit: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	readings := map[string]any{"outdoor_temp": int64(50), "external_temp": int64(6)}
	ui.Observe(t.Context(), "operating_data", readings)
	ui.Observe(t.Context(), "advanced_data", map[string]any{"outdoor_temp": int64(999)})
	for _, stream := range []bool{false, true} {
		status, _ := ui.statusSnapshot(stream)
		if status.Data["operating_data"].Values["outdoor_temp"] != float64(10) ||
			status.Data["operating_data"].Values["external_temp"] != int64(6) ||
			status.Data["advanced_data"].Values["outdoor_temp"] != int64(999) || readings["outdoor_temp"] != int64(50) {
			t.Fatalf("unexpected weather normalization: %+v", status.Data)
		}
	}
	result := httptest.NewRecorder()
	ui.Handler().ServeHTTP(result, httptest.NewRequest(http.MethodGet,
		"/api/history?series=operating_data.outdoor_temp&series=operating_data.external_temp", nil))
	var series map[string][]point
	if err := json.Unmarshal(result.Body.Bytes(), &series); err != nil || result.Code != http.StatusOK {
		t.Fatalf("outdoor weather history status %d: %s, %v", result.Code, result.Body, err)
	}
	outdoor, sensor := series["operating_data.outdoor_temp"], series["operating_data.external_temp"]
	if len(outdoor) != 1 || outdoor[0].Value != 10 || len(sensor) != 1 || sensor[0].Value != 6 {
		t.Fatalf("unexpected weather history conversion: %v", series)
	}
}

type settingsFixture struct {
	readOnlyFixture
	temperature atomic.Int64
}

func (fixture *settingsFixture) Get(ctx context.Context, function nbe.Function, path string) (*nbe.NBEResponse, error) {
	if function == nbe.GetSetupFunction && (path == "boiler.*" || path == "boiler.temp") {
		return &nbe.NBEResponse{Payload: map[string]any{"temp": fixture.temperature.Load()}}, nil
	}
	return fixture.readOnlyFixture.Get(ctx, function, path)
}

func TestSettingReloadUsesCurrentControllerValue(t *testing.T) {
	fixture := &settingsFixture{}
	fixture.temperature.Store(60)
	write := func(_ context.Context, key string, value []byte) error {
		if key != "boiler.temp" || string(value) != "67" {
			t.Fatalf("unexpected simulated write %q = %q", key, value)
		}
		fixture.temperature.Store(67)
		return nil
	}
	ui, err := New(t.Context(), slog.Default(), fixture, "TEST", t.TempDir(), Options{Write: write})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	ui.Observe(t.Context(), "operating_data", map[string]any{"boiler_temp": int64(45)})
	oldPoll := map[string]any{"temp": int64(60)}
	ui.Observe(t.Context(), "boiler", oldPoll)
	handler := ui.Handler()
	request := httptest.NewRequest(http.MethodPut, "/api/settings/boiler/temp", strings.NewReader(`{"current":"60","value":"67"}`))
	request.Header.Set("X-Boiler-Mate", "1")
	request.Header.Set("Content-Type", "application/json")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusNoContent {
		t.Fatalf("save returned %d: %s", result.Code, result.Body.String())
	}

	readTemperature := func(path string) float64 {
		t.Helper()
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
		var fields []field
		if err := json.Unmarshal(result.Body.Bytes(), &fields); err != nil || result.Code != http.StatusOK || len(fields) != 1 {
			t.Fatalf("read settings returned %d: %s, %v", result.Code, result.Body.String(), err)
		}
		return fields[0].Value.(float64)
	}
	if got := readTemperature("/api/settings/boiler"); got != 67 {
		t.Fatalf("immediate read after write returned %v, want 67", got)
	}
	ui.Observe(t.Context(), "boiler", oldPoll)
	if got := readTemperature("/api/settings/boiler?fresh=1"); got != 67 {
		t.Fatalf("fresh read with a stale poll returned %v, want 67", got)
	}
}

type trip2Fixture struct {
	readOnlyFixture
	value int64
}

func (fixture *trip2Fixture) Get(ctx context.Context, function nbe.Function, path string) (*nbe.NBEResponse, error) {
	if function == nbe.GetSetupFunction && path == "hopper.trip2" {
		return &nbe.NBEResponse{Payload: map[string]any{"trip2": fixture.value}}, nil
	}
	return fixture.readOnlyFixture.Get(ctx, function, path)
}

func TestTrip2VerifiesControllerReadback(t *testing.T) {
	for _, check := range []struct {
		name  string
		value int64
		want  int
	}{
		{"change confirmed", 123, http.StatusNoContent},
		{"value still reads zero", 0, http.StatusConflict},
	} {
		t.Run(check.name, func(t *testing.T) {
			fixture := &trip2Fixture{}
			writes := 0
			write := func(_ context.Context, key string, value []byte) error {
				if key != "hopper.trip2" || string(value) != "123" {
					t.Fatalf("unexpected simulated write %q = %q", key, value)
				}
				writes++
				fixture.value = check.value
				return nil
			}
			ui, err := New(t.Context(), slog.Default(), fixture, "TEST", t.TempDir(), Options{Write: write})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ui.Close() })
			ui.Observe(t.Context(), "operating_data", map[string]any{"boiler_temp": int64(60)})
			ui.Observe(t.Context(), "hopper", map[string]any{"trip2": int64(0)})
			request := httptest.NewRequest(http.MethodPut, "/api/settings/hopper/trip2", strings.NewReader(`{"current":"0","value":"123"}`))
			request.Header.Set("X-Boiler-Mate", "1")
			request.Header.Set("Content-Type", "application/json")
			result := httptest.NewRecorder()
			ui.Handler().ServeHTTP(result, request)
			if result.Code != check.want || writes != 1 || !ui.snapshots["hopper"].At.IsZero() {
				t.Fatalf("status %d, writes %d, body %s", result.Code, writes, result.Body.String())
			}
		})
	}
}

func TestVendorOptionsRespectControllerRange(t *testing.T) {
	oneBit := &settingRange{Max: 1}
	if options := settingOptionKind("boiler.timer", oneBit).options(oneBit, false, nil); len(options) != 2 || options[0].Label != "Off" || options[1].Label != "On" {
		t.Fatalf("incorrect Boolean options: %+v", options)
	}
	if options := settingOptionKind("hopper.distance_sensor", oneBit).options(oneBit, false, nil); len(options) != 3 || options[0].Disabled || options[1].Disabled || !options[2].Disabled {
		t.Fatalf("incorrect distance sensor options: %+v", options)
	}
	if options := settingOptionKind("weather.input_reference", nil).options(nil, true, nil); len(options) != 21 || options[0].Label != "www" || options[20].Value != "20" {
		t.Fatalf("incorrect expansion-board input options: %+v", options)
	}
}

func TestUnifiedEventFilters(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	for _, kind := range []string{"alarm", "info", "state", "command"} {
		if err := ui.store.addEvent(t.Context(), time.Now(), kind, kind); err != nil {
			t.Fatal(err)
		}
	}
	handler := ui.Handler()
	mark := httptest.NewRequest(http.MethodPost, "/api/notifications/2/read", nil)
	mark.Header.Set("X-Boiler-Mate", "1")
	marked := httptest.NewRecorder()
	handler.ServeHTTP(marked, mark)
	if marked.Code != http.StatusNoContent {
		t.Fatalf("could not mark information read: %d %s", marked.Code, marked.Body.String())
	}
	for _, check := range []struct {
		path string
		want []string
	}{
		{"/api/events", []string{"command", "state", "info", "alarm"}},
		{"/api/events?filter=unread", []string{"command", "alarm"}},
		{"/api/events?filter=unread&before=4", []string{"alarm"}},
		{"/api/events?filter=state", []string{"state"}},
		{"/api/events?filter=notices", []string{"command", "info", "alarm"}},
		{"/api/notifications", []string{"command", "info", "alarm"}},
	} {
		t.Run(check.path, func(t *testing.T) {
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, check.path, nil))
			var rows []event
			if err := json.Unmarshal(result.Body.Bytes(), &rows); err != nil || result.Code != http.StatusOK {
				t.Fatalf("status %d, body %s, error %v", result.Code, result.Body.String(), err)
			}
			var kinds []string
			for _, row := range rows {
				kinds = append(kinds, row.Kind)
			}
			if !slices.Equal(kinds, check.want) {
				t.Fatalf("returned %v, want %v", kinds, check.want)
			}
		})
	}
}

func TestControllerInformationEvents(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })

	const startup = "Startup offset applied to the oxygen target."
	const noLight = "The photo sensor detected no light for more than two minutes."
	const legacy = "Controller information code 16"
	const unknown = "Controller information code 54"
	for _, check := range []struct{ raw, want string }{
		{"16", startup},
		{"16, 4", startup + " · " + noLight},
		{"54,4", unknown + " · " + noLight},
		{unknown, unknown},
		{"Controller is ready", "Controller is ready"},
	} {
		if message := infoMessage(check.raw); message != check.want {
			t.Errorf("infoMessage(%q) = %q, want %q", check.raw, message, check.want)
		}
	}
	for _, entry := range []struct{ kind, message string }{
		{"info", legacy}, {"info", "16,4"}, {"alarm", legacy},
	} {
		if err := ui.store.addEvent(t.Context(), time.Now(), entry.kind, entry.message); err != nil {
			t.Fatal(err)
		}
	}

	response := httptest.NewRecorder()
	ui.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	var rows []event
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil || response.Code != http.StatusOK {
		t.Fatalf("status %d, body %s, error %v", response.Code, response.Body.String(), err)
	}
	if len(rows) != 3 || rows[0].Message != legacy || rows[1].Message != startup+" · "+noLight || rows[2].Message != startup {
		t.Fatalf("incorrect event messages: %+v", rows)
	}
}

func TestFiringEventsExplainOutputAndSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *UI {
		t.Helper()
		ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ui.Close() })
		return ui
	}
	ui := open()
	if err := ui.store.addEvent(t.Context(), time.Now(), "state", "Power"); err != nil {
		t.Fatal(err)
	}
	if err := ui.Close(); err != nil {
		t.Fatal(err)
	}
	ui = open()
	firing := map[string]any{"state_text": "Power", "power_pct": int64(90), "power_kw": nbe.RoundedFloat(36)}
	ui.Observe(t.Context(), "operating_data", firing)
	ui.Observe(t.Context(), "operating_data", map[string]any{"state_text": "Pause"})
	ui.Observe(t.Context(), "operating_data", firing)
	if err := ui.Close(); err != nil {
		t.Fatal(err)
	}
	ui = open()
	ui.Observe(t.Context(), "operating_data", map[string]any{"state_text": "Power", "power_pct": int64(75)})
	reply := requestJSON(t, ui, http.MethodGet, "/api/events?filter=state", nil, http.StatusOK)
	var rows []event
	if err := json.Unmarshal(reply.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	var messages []string
	for _, event := range rows {
		messages = append(messages, event.Message)
	}
	want := []string{"Burner firing · 90% · 36.0 kW", "Pause", "Burner firing"}
	if !slices.Equal(messages, want) {
		t.Fatalf("got %v, want %v", messages, want)
	}
}

func TestDashboardConvertsLiveAndStoredPelletReadings(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	values := map[string]any{"total_consumption_24hours": int64(39), "dhw_consumption_24hours": int64(2), "dhw_part_24hours": int64(5)}
	ui.Observe(t.Context(), "advanced_data", values)
	for _, streamed := range []bool{false, true} {
		status, _ := ui.statusSnapshot(streamed)
		readings := status.Data["advanced_data"].Values
		if readings["total_consumption_24hours"] != 3.9 || readings["dhw_consumption_24hours"] != int64(2) ||
			readings["dhw_part_24hours"] != int64(5) || values["total_consumption_24hours"] != int64(39) {
			t.Fatalf("unexpected normalized readings: %v (source %v)", readings, values)
		}
	}
	reply := requestJSON(t, ui, http.MethodGet, "/api/history?series=advanced_data.total_consumption_24hours", nil, http.StatusOK)
	var data map[string][]point
	if err := json.Unmarshal(reply.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	points := data["advanced_data.total_consumption_24hours"]
	if len(points) != 1 || points[0].Value != 3.9 {
		t.Fatalf("unexpected consumption history: %v", points)
	}
}

func TestStatusStream(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	ui.Observe(t.Context(), "misc", map[string]any{"clock_hour": int64(12)})
	ui.Observe(t.Context(), "operating_data", map[string]any{"boiler_temp": int64(42)})
	server := httptest.NewUnstartedServer(ui.Handler())
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	response, err := client.Get(server.URL + "/api/status/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("unexpected stream response: %s %v", response.Status, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	readEvent := func(want float64, revision uint64, fahrenheit bool) {
		t.Helper()
		line, err := reader.ReadString('\n')
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if err != nil || !ok {
			t.Fatalf("could not read stream event: %q %v", line, err)
		}
		var status dashboardStatus
		if err := json.Unmarshal([]byte(value), &status); err != nil {
			t.Fatal(err)
		}
		if got := status.Data["operating_data"].Values["boiler_temp"]; got != want || status.EventRevision != revision ||
			status.Fahrenheit != fahrenheit || !status.Online || status.Control || len(status.Data) != 1 {
			t.Fatalf("unexpected dashboard status: %+v", status)
		}
		if separator, err := reader.ReadString('\n'); separator != "\n" || err != nil {
			t.Fatalf("invalid event separator %q: %v", separator, err)
		}
	}
	readEvent(42, 0, false)
	time.Sleep(250 * time.Millisecond)
	ui.Observe(t.Context(), "operating_data", map[string]any{"boiler_temp": int64(43)})
	readEvent(43, 0, false)

	ui.Observe(t.Context(), "misc", map[string]any{"fahrenheit": int64(1)})
	readEvent(43, 0, true)

	ui.addEvent(t.Context(), time.Now(), "info", "New fixture notice")
	readEvent(43, 1, true)

	mark := httptest.NewRequest(http.MethodPost, "/api/notifications/1/read", nil)
	mark.Header.Set("X-Boiler-Mate", "1")
	marked := httptest.NewRecorder()
	ui.Handler().ServeHTTP(marked, mark)
	if marked.Code != http.StatusNoContent {
		t.Fatalf("could not mark the notice read: %d %s", marked.Code, marked.Body.String())
	}
	readEvent(43, 2, true)
}

func TestDesktopNoticeStream(t *testing.T) {
	ui, err := New(t.Context(), slog.Default(), readOnlyFixture{}, "TEST", t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	handler := ui.Handler()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 3 * time.Second

	open := func(after string) (*http.Response, *bufio.Scanner) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/notifications/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		if after != "" {
			req.URL.RawQuery = "after=0"
			req.Header.Set("Last-Event-ID", after)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = response.Body.Close() })
		if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("unexpected stream response: %s %v", response.Status, response.Header)
		}
		return response, bufio.NewScanner(response.Body)
	}
	assertFrame := func(scanner *bufio.Scanner, id string, messages ...string) {
		t.Helper()
		if !scanner.Scan() || scanner.Text() != "id: "+id {
			t.Fatalf("expected notice cursor %s, got %q (%v)", id, scanner.Text(), scanner.Err())
		}
		if !scanner.Scan() {
			t.Fatalf("could not read notice data: %v", scanner.Err())
		}
		value, ok := strings.CutPrefix(scanner.Text(), "data: ")
		var rows []event
		if err := json.Unmarshal([]byte(value), &rows); !ok || err != nil {
			t.Fatalf("invalid notice data %q: %v", scanner.Text(), err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row.Message)
		}
		if !slices.Equal(got, messages) || !scanner.Scan() || scanner.Text() != "" {
			t.Fatalf("expected notices %v and a separator, got %v and %q", messages, got, scanner.Text())
		}
	}
	ui.addEvent(t.Context(), time.Now(), "info", "Old notice")
	response, scanner := open("")
	assertFrame(scanner, "1")
	ui.addEvent(t.Context(), time.Now(), "state", "Standby")
	ui.addEvent(t.Context(), time.Now(), "command", "Controller acknowledged the command")
	ui.addEvent(t.Context(), time.Now(), "alarm", "New alarm")
	assertFrame(scanner, "4", "New alarm")
	_ = response.Body.Close()

	ui.addEvent(t.Context(), time.Now(), "info", "Already read")
	mark := httptest.NewRequest(http.MethodPost, "/api/notifications/5/read", nil)
	mark.Header.Set("X-Boiler-Mate", "1")
	marked := httptest.NewRecorder()
	handler.ServeHTTP(marked, mark)
	if marked.Code != http.StatusNoContent {
		t.Fatalf("could not mark the notice read: %d %s", marked.Code, marked.Body.String())
	}
	ui.addEvent(t.Context(), time.Now(), "connection", "Connection interrupted")
	ui.addEvent(t.Context(), time.Now(), "info", "New information")
	response, scanner = open("4")
	assertFrame(scanner, "4")
	assertFrame(scanner, "7", "Connection interrupted", "New information")
	_ = response.Body.Close()
}

func TestTimerRange(t *testing.T) {
	bounds := &settingRange{Max: 111111111111}
	for _, check := range []struct {
		value string
		want  bool
	}{{"000010010011", true}, {"101", true}, {"2", false}, {"0.1", false}, {"-1", false}} {
		if got := validSettingValue(check.value, bounds, true); got != check.want {
			t.Errorf("timer %q = %v, want %v", check.value, got, check.want)
		}
	}
}

func TestControllerListsFromSimulatedBoiler(t *testing.T) {
	mock, err := nbe.NewMockBoiler("SIM123")
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mock.Stop)
	boiler, err := nbe.Open(t.Context(), &url.URL{Scheme: "udp", Host: mock.GetAddr()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(boiler.Close)
	ui, err := New(t.Context(), slog.Default(), boiler, boiler.Serial, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ui.Close() })
	handler := ui.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
		return result
	}

	for path, want := range map[string]string{
		"/api/controller/events":                                             `{"time":`,
		"/api/controller/events?at=1732442400":                               `"date":"241124","clock":"101500","type":0,"fields":["12","60","65"]}`,
		"/api/controller/values?names=boiler_temp,state":                     `"boiler_temp":62.50`,
		"/api/controller/chart?from=1732442200&to=1732442400&step=1&ids=0,3": `"values":[0,3]`,
		"/api/controller/versions":                                           `[{"date":"150203","version":"0616","releaseType":"0"},`,
		"/api/controller/sensors":                                            `{"mac":"00:11:22:33:44:55","temperature":21.5,"battery":3.1,"timeout":3600,"secondsSinceReading":42,"unknown":"0","transmissionsSent":128}`,
	} {
		if result := get(path); result.Code != http.StatusOK || !strings.Contains(result.Body.String(), want) {
			t.Errorf("%s = %d %s, want %s", path, result.Code, result.Body.String(), want)
		}
	}
	for _, path := range []string{"/api/controller/events?at=soon", "/api/controller/events?at=-5", "/api/controller/events?at=99999999999", "/api/controller/chart?ids=1", "/api/controller/values?names=a,a"} {
		if result := get(path); result.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", path, result.Code, result.Body.String())
		}
	}

	for path, function := range map[string]nbe.Function{
		"/api/controller/events":   nbe.GetEventLogFunction,
		"/api/controller/versions": nbe.GetAvailableProgramsFunction,
		"/api/controller/sensors":  nbe.GetRemoteSensorsFunction,
	} {
		mock.SetRawReply(function, 0, "")
		if result := get(path); result.Code != http.StatusOK || strings.TrimSpace(result.Body.String()) != "[]" {
			t.Errorf("%s with an empty list = %d %s", path, result.Code, result.Body.String())
		}
		mock.SetRawReply(function, 0, "unexpected")
		if result := get(path); result.Code != http.StatusBadGateway || !strings.Contains(result.Body.String(), `"error"`) {
			t.Errorf("%s with a malformed reply = %d %s", path, result.Code, result.Body.String())
		}
		mock.SetRawReply(function, 2, "")
		if result := get(path); result.Code != http.StatusServiceUnavailable || !strings.Contains(result.Body.String(), `"error"`) {
			t.Errorf("%s with a rejected request = %d %s", path, result.Code, result.Body.String())
		}
	}

	mock.SetRawReply(nbe.CustomRequestFunction, 1, "")
	if result := get("/api/controller/values?names=boiler_temp,state"); result.Code != http.StatusOK ||
		!strings.Contains(result.Body.String(), `"boiler_temp":62.50`) || !strings.Contains(result.Body.String(), `"state":`) {
		t.Errorf("selected values on a controller without compact reads = %d %s", result.Code, result.Body.String())
	}
	if result := get("/api/controller/values?names=boiler_temp,unknown_value"); result.Code != http.StatusBadRequest {
		t.Errorf("missing selected value = %d %s", result.Code, result.Body.String())
	}

	// The controller's log does not touch the events Boiler Mate records itself.
	if result := get("/api/events"); result.Code != http.StatusOK || strings.TrimSpace(result.Body.String()) != "[]" {
		t.Errorf("local events = %d %s", result.Code, result.Body.String())
	}
	if mock.WriteAttempts() != 0 {
		t.Fatal("a dashboard read sent a settings write")
	}
}
