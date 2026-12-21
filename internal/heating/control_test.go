package heating

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const (
	north   = "homeassistant/climate/north/config"
	south   = "homeassistant/climate/south/config"
	outdoor = "homeassistant/device/weather/config"
)

func newTestControl(t *testing.T, settings Settings) *Control {
	t.Helper()
	control := New(t.TempDir(), "test", slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{Write: func(context.Context, string, int, func() bool) error { return nil }})
	if err := control.Set(settings); err != nil {
		t.Fatal(err)
	}
	return control
}

func TestThermostatDemandAndDropout(t *testing.T) {
	s := defaultSettings()
	s.ZoneControl = true
	s.Thermostats = []string{north, south}
	c := newTestControl(t, s)
	c.Receive(north, []byte(`{"act_t":"north/action","avty_t":"north/status"}`), true)
	c.Receive(south, []byte(`{"action_topic":"south/action"}`), true)
	c.Receive("north/status", []byte("online"), true)
	c.Receive("north/action", []byte("heating"), true)
	c.Receive("south/action", []byte("idle"), true)
	c.boiler = "OFF"
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("one thermostat heating = %+v, want start", got)
	}
	c.boiler = "ON"
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("already enabled = %+v", got)
	}

	c.Receive("north/status", []byte("offline"), false)
	c.Receive("north/action", []byte("heating"), true)
	c.Receive("north/status", []byte("online"), false)
	now := time.Now()
	if action := c.active[north].currentAction(now); action != "" {
		t.Fatalf("recovered thermostat reused stale action %q", action)
	}
	if got := nextAt(c, now.Add(time.Minute)); got.key != "" {
		t.Fatalf("issued %+v during dropout grace", got)
	}
	c.Receive("north/action", []byte("heating"), false)
	if got := nextAt(c, now.Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v after thermostat recovered and still wants heat", got)
	}

	c.Receive("north/status", []byte("offline"), false)
	c.Receive("south/action", []byte("heating"), false)
	if got := nextAt(c, now.Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v while another thermostat demands heat", got)
	}
	c.Receive("south/action", []byte("idle"), false)
	if got := nextAt(c, now.Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v while the last demand from a thermostat is unknown", got)
	}
	c.Receive("north/status", []byte("online"), false)
	c.Receive("north/action", []byte("idle"), false)
	if got := nextAt(c, now.Add(time.Minute)); got.key != "" {
		t.Fatalf("issued %+v from a recovering thermostat", got)
	}
	ready := now.Add(3 * time.Minute)
	if got := nextAt(c, ready); got.key != "" {
		t.Fatalf("issued %+v before all thermostats had confirmed idle demand for ten seconds", got)
	}
	stopped := ready.Add(11 * time.Second)
	if got := nextAt(c, stopped); got.key != Stop {
		t.Fatalf("confirmed idle after thermostat recovery = %+v, want stop", got)
	}
	c.LastPowerAt, c.LastPowerKey = stopped, Stop
	c.boiler = "OFF"
	c.Receive("south/action", []byte("heating"), false)
	if got := nextAt(c, now.Add(4*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v during minimum cycle interval", got)
	}
	if got := nextAt(c, now.Add(6*time.Minute)); got.key != Start {
		t.Fatalf("after minimum cycle interval = %+v, want start", got)
	}
}

func TestDiscoveryRemovalAndBrokerLoss(t *testing.T) {
	s := defaultSettings()
	s.ZoneControl = true
	s.Thermostats = []string{north}
	c := newTestControl(t, s)
	c.boiler = "ON"
	if got := nextAt(c, time.Now().Add(time.Hour)); got.key != "" {
		t.Fatalf("issued %+v before any usable thermostat state", got)
	}
	c.Receive(north, []byte(`{"action_topic":"north/action"}`), true)
	c.Receive("north/action", []byte("heating"), false)
	c.Receive(north, nil, false)
	if got := nextAt(c, time.Now().Add(time.Minute)); got.key != "" {
		t.Fatalf("issued %+v during discovery removal grace", got)
	}
	c.Receive(north, []byte(`{"action_topic":"north/action"}`), true)
	c.Receive("north/action", []byte("heating"), true)
	c.Disconnected()
	c.boiler = "OFF"
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v after disconnect using previous demand", got)
	}
	c.boiler = "ON"
	if got := nextAt(c, time.Now().Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v after prolonged broker loss", got)
	}
	c.Receive(north, []byte(`{"action_topic":"north/action"}`), true)
	c.Receive("north/action", []byte("idle"), true)
	c.Disconnected()
	if got := nextAt(c, time.Now().Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v after a brief broker reconnect reported idle", got)
	}
}

func TestOutdoorOverrideAndPowerBands(t *testing.T) {
	s := defaultSettings()
	s.ZoneControl, s.OutdoorControl, s.Unit = true, true, "F"
	s.Thermostats, s.OutdoorSensor = []string{north}, outdoor+"#outside"
	s.StopAt, s.RestartDelta = pointer(65.0), 3
	s.Bands = []Band{{MaxPower: 90}, {From: pointer(50.0), MaxPower: 55}}
	c := newTestControl(t, s)
	c.Receive(north, []byte(`{"action_topic":"north/action"}`), true)
	c.Receive("north/action", []byte("heating"), true)
	c.Receive(outdoor, []byte(`{"~":"weather","avty_t":"~/availability","cmps":{"outside":{"p":"sensor","dev_cla":"temperature","unit_of_meas":"°F","stat_t":"~/state","val_tpl":"{{ value_json.temperature }}"}}}`), true)
	c.Receive("weather/availability", []byte("online"), true)
	c.boiler = "OFF"
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v before reading outdoor sensor", got)
	}

	c.Receive("weather/state", []byte(`{"temperature":57}`), true)
	c.Observe("regulation", map[string]any{"boiler_power_min": int64(30), "boiler_power_max": int64(90)})
	if got := nextAt(c, time.Now()); got != (command{key: MaxPower, value: 55}) {
		t.Fatalf("with cooler reading = %+v, want 55%% before start", got)
	}
	c.Observe("regulation", map[string]any{"boiler_power_min": int64(60), "boiler_power_max": int64(90)})
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v for band below controller minimum", got)
	}
	c.Observe("regulation", map[string]any{"boiler_power_min": int64(30), "boiler_power_max": int64(55)})
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("confirmed cap = %+v, want start", got)
	}

	c.boiler = "ON"
	c.LastPowerAt, c.LastPowerKey = time.Now(), Start
	c.Receive("weather/state", []byte(`{"temperature":65}`), false)
	if got := nextAt(c, time.Now()); got != (command{key: Stop, value: 1, outdoorStop: true}) {
		t.Fatalf("warm cutoff = %+v, want stop despite active thermostat and cooldown", got)
	}
	c.boiler = "OFF"
	c.LastPowerAt, c.LastPowerKey = time.Now(), Stop
	c.Receive("weather/state", []byte(`{"temperature":63}`), false)
	if got := nextAt(c, time.Now().Add(3*time.Minute)); got.key != "" || !c.cutoff {
		t.Fatalf("inside hysteresis = %+v, cutoff %t", got, c.cutoff)
	}
	c.Receive("weather/state", []byte(`{"temperature":61}`), false)
	if got := nextAt(c, time.Now()); got.key != "" || c.cutoff {
		t.Fatalf("cool but minimum off interval = %+v, cutoff %t", got, c.cutoff)
	}
	now := time.Now().Add(3 * time.Minute)
	c.capAt = now
	if got := nextAt(c, now); got.key != Start {
		t.Fatalf("cold after minimum off interval = %+v, want start", got)
	}
	if got := nextAt(c, time.Now().Add(time.Hour)); got.key != "" {
		t.Fatalf("issued %+v with stale temperature", got)
	}
}

func TestOutdoorOnlyResumesItsOwnStopAfterRestart(t *testing.T) {
	s := defaultSettings()
	s.OutdoorControl, s.OutdoorSensor, s.StopAt = true, outdoor+"#outside", pointer(20.0)
	c := newTestControl(t, s)
	c.write = func(_ context.Context, key string, _ int, current func() bool) error {
		if key != Stop || !current() {
			t.Fatalf("unexpected outdoor-only command %q", key)
		}
		return nil
	}
	discover := func(c *Control) {
		c.Receive(outdoor, []byte(`{"cmps":{"outside":{"p":"sensor","dev_cla":"temperature","unit_of_meas":"°C","stat_t":"outside"}}}`), true)
	}
	discover(c)
	c.Receive("outside", []byte("18"), false)
	c.boiler = "OFF"
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v for a boiler already off before the cutoff", got)
	}
	c.Receive("outside", []byte("21"), false)
	c.Observe("operating_data", map[string]any{"state_on": "ON"})
	c.apply(t.Context())
	restarted := New(filepath.Dir(c.path), "test", c.logger, Options{Write: c.write})
	discover(restarted)
	restarted.Receive("outside", []byte("17"), false)
	restarted.Observe("operating_data", map[string]any{"state_on": "OFF"})
	if got := nextAt(restarted, time.Now().Add(3*time.Minute)); got.key != Start {
		t.Fatalf("outdoor cutoff release after restart = %+v, want start", got)
	}
}

func TestOutdoorSensorFlappingHoldsPower(t *testing.T) {
	s := defaultSettings()
	s.OutdoorControl, s.OutdoorSensor, s.StopAt = true, outdoor+"#outside", pointer(20.0)
	c := newTestControl(t, s)
	c.Receive(outdoor, []byte(`{"avty_t":"weather/status","cmps":{"outside":{"p":"sensor","dev_cla":"temperature","unit_of_meas":"°C","stat_t":"outside"}}}`), true)
	c.Receive("weather/status", []byte("online"), true)
	c.Receive("outside", []byte("21"), true)
	c.boiler = "ON"
	if got := nextAt(c, time.Now()); got.key != Stop {
		t.Fatalf("fresh warm cutoff = %+v, want stop", got)
	}

	c.Receive("weather/status", []byte("offline"), false)
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v using the stale warm cutoff", got)
	}
	c.OutdoorResume = true
	c.boiler = "OFF"
	c.Receive("weather/status", []byte("online"), false)
	c.Receive("outside", []byte("17"), false)
	if got := nextAt(c, time.Now().Add(time.Minute)); got.key != "" {
		t.Fatalf("issued %+v using a brief cold reading after recovery", got)
	}
	c.Receive("weather/status", []byte("offline"), false)
	if got := nextAt(c, time.Now().Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v during a second outage", got)
	}
	c.Receive("weather/status", []byte("online"), false)
	c.Receive("outside", []byte("17"), false)
	if got := nextAt(c, time.Now().Add(3*time.Minute)); got.key != Start {
		t.Fatalf("stable cold reading after recovery = %+v, want start", got)
	}
}

func TestZoneAndOutdoorControlAreIndependent(t *testing.T) {
	s := defaultSettings()
	s.Thermostats, s.OutdoorSensor, s.StopAt = []string{north}, outdoor+"#outside", pointer(20.0)
	s.Bands = []Band{{MaxPower: 75}}
	s.ZoneControl = true
	c := newTestControl(t, s)
	c.Receive(north, []byte(`{"action_topic":"north/action"}`), true)
	c.Receive("north/action", []byte("heating"), false)
	c.Receive(outdoor, []byte(`{"cmps":{"outside":{"p":"sensor","dev_cla":"temperature","unit_of_meas":"°C","stat_t":"outside"}}}`), true)
	c.boiler = "OFF"
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("outdoor sensor without a reading blocked zone-only demand: %+v", got)
	}
	c.Receive("outside", []byte("21"), false)
	if status := c.Snapshot(); status.OutdoorTemperature == nil || status.CutoffActive || status.BandPower != nil {
		t.Fatalf("zone-only control evaluated outdoor rules: %+v", status)
	}
	s.ZoneControl, s.OutdoorControl = false, true
	s.Bands = nil
	if err := c.Set(s); err != nil {
		t.Fatal(err)
	}
	c.boiler = "ON"
	if got := nextAt(c, time.Now()); got.key != Stop || !got.outdoorStop {
		t.Fatalf("outdoor-only control did not stop a warm boiler: %+v", got)
	}
	c.boiler = "OFF"
	c.Receive("outside", []byte("17"), false)
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("a monitored thermostat started the boiler: %+v", got)
	}
	c.OutdoorResume = true
	c.Receive("north/action", []byte("idle"), false)
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("a monitored thermostat blocked outdoor-only resume: %+v", got)
	}
}

func TestLegacyControlSettingsMigrateEachConfiguredRule(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		legacy, zone, outdoor bool
		wantZone, wantOutdoor bool
	}{
		{name: "off", zone: true, outdoor: true},
		{name: "zones", legacy: true, zone: true, wantZone: true},
		{name: "outdoor", legacy: true, outdoor: true, wantOutdoor: true},
		{name: "both", legacy: true, zone: true, outdoor: true, wantZone: true, wantOutdoor: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			s := defaultSettings()
			// The selected sensor alone was usable for monitoring with legacy control on.
			s.OutdoorSensor = outdoor + "#outside"
			if tt.zone {
				s.Thermostats = []string{north}
			}
			if tt.outdoor {
				s.StopAt = pointer(20)
			}
			legacy := struct {
				Serial   string `json:"serial"`
				Settings struct {
					settingsJSON
					ZoneControl    bool `json:"zoneControl,omitempty"`
					OutdoorControl bool `json:"outdoorControl,omitempty"`
					Enabled        bool `json:"enabled"`
				} `json:"settings"`
			}{Serial: "test"}
			legacy.Settings.settingsJSON, legacy.Settings.Enabled = settingsJSON(s), tt.legacy
			data, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "external-heating.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			c := New(dir, "test", slog.Default(), Options{})
			status := c.Snapshot()
			if status.Error != "" || status.Settings.ZoneControl != tt.wantZone || status.Settings.OutdoorControl != tt.wantOutdoor || status.Settings.OutdoorSensor != s.OutdoorSensor {
				t.Fatalf("migrated settings = %+v", status)
			}
		})
	}
}

func TestZigbeeActionAndAvailability(t *testing.T) {
	specs := readDiscovery(north, "climate", []byte(`{
		"act_t":"zigbee/thermostat","act_tpl":"{% if \"running_state_1\" in value_json %}{% set values = {None:None,'idle':'idle','heat':'heating','cool':'cooling','fan_only':'fan'} %}{{ values[value_json[\"running_state_1\"]] }}{% endif %}",
		"avty":[{"t":"zigbee/bridge","val_tpl":"{{ value_json.state }}"},{"topic":"zigbee/thermostat/availability"}],"avty_mode":"all"
	}`))
	if len(specs) != 1 || specs[0].Problem != "" {
		t.Fatalf("discovery = %+v", specs)
	}
	in := newInput(specs[0])
	now := time.Now()
	in.receive("zigbee/thermostat/availability", []byte("online"), true, now)
	in.receive("zigbee/thermostat", []byte(`{"running_state_1":"heat","system_mode":"heat"}`), true, now)
	if got := in.currentAction(now); got != "" {
		t.Fatalf("action available before both availability topics: %q", got)
	}
	in.receive("zigbee/bridge", []byte(`{"state":"online"}`), true, now)
	in.receive("zigbee/thermostat", []byte(`{"local_temperature":19}`), false, now)
	if got := in.currentAction(now); got != "heating" {
		t.Fatalf("action after partial payload = %q, want heating", got)
	}
	in.receive("zigbee/thermostat", []byte(`{"running_state_1":"idle","system_mode":"heat"}`), false, now)
	if got := in.currentAction(now); got != "idle" {
		t.Fatalf("idle thermostat in heat mode = %q", got)
	}
}

func TestRTL433OutdoorTemperature(t *testing.T) {
	specs := readDiscovery("homeassistant/sensor/Acurite/temperature/config", "sensor", []byte(`{
		"device_class":"temperature", "unit_of_measurement":"°C", "state_topic":"rtl_433/temperature_C",
		"value_template":"{{ value|float|round(1) }}"
	}`))
	if len(specs) != 1 || specs[0].Problem != "" {
		t.Fatalf("discovery = %+v", specs)
	}
	in := newInput(specs[0])
	now := time.Now()
	in.receive("rtl_433/temperature_C", []byte("4.86"), false, now)
	if value, ok := in.currentTemperature(now, time.Minute); !ok || value != 4.9 {
		t.Fatalf("outdoor temperature = %v, %t", value, ok)
	}
}

func TestZWaveDirectThermostat(t *testing.T) {
	const node = "zwave/Dining_Room/Downstairs_Thermostat"
	const operating = node + "/thermostat_operating_state/endpoint_0/state"
	const gateway = "zwave/_CLIENTS/ZWAVE_GATEWAY-broker/status"
	s := defaultSettings()
	s.ZoneControl, s.Thermostats = true, []string{operating}
	c := newTestControl(t, s)
	c.boiler = "OFF"
	c.Receive(operating, []byte(`{"value":1}`), true)
	if inputs := c.Snapshot().Inputs; len(inputs) != 1 || inputs[0].Name != "Downstairs Thermostat" || inputs[0].Problem == "" {
		t.Fatalf("discovery without gateway availability = %+v", inputs)
	}
	c.Receive(gateway, []byte(`{"value":true}`), true)
	c.Receive(node+"/status", []byte(`{"value":true,"status":"Alive"}`), true)
	c.Receive(operating, []byte(`{"value":1}`), true)
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v before driver readiness", got)
	}
	c.Receive("zwave/driver/status", []byte("true"), true)
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("ready gateway and heating = %+v, want start", got)
	}
	c.Receive(gateway, []byte(`{"value":false}`), false)
	c.Receive(operating, []byte(`{"value":1}`), true)
	c.Receive(gateway, []byte(`{"value":true}`), false)
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v using stale heat demand after gateway reconnect", got)
	}
	c.Receive(operating, []byte(`{"value":8}`), false)
	if got := nextAt(c, time.Now()); got.key != "" {
		t.Fatalf("issued %+v before the recovered gateway was stable", got)
	}
	if got := nextAt(c, time.Now().Add(3*time.Minute)); got.key != Start {
		t.Fatalf("stable second-stage heat demand = %+v, want start", got)
	}
}

func nextAt(c *Control, now time.Time) command {
	c.boilerAt = now
	got, _ := c.plan(now)
	return got
}

func pointer(value float64) *float64 { return &value }

func TestDashboardHeatingSetpoints(t *testing.T) {
	const node = "zwave/Dining_Room/Downstairs_Thermostat"
	const operating = node + "/thermostat_operating_state/endpoint_0/state"
	const target = node + "/thermostat_setpoint/endpoint_0/setpoint/1"
	const gateway = "zwave/_CLIENTS/ZWAVE_GATEWAY-broker/status"
	c := New(t.TempDir(), "test", slog.Default(), Options{DashboardReadings: true, ThermostatUnit: "F"})
	settings := c.Snapshot().Settings
	settings.Unit, settings.Thermostats = "C", []string{operating, north}
	if err := c.Set(settings); err != nil {
		t.Fatal(err)
	}
	var topics []string
	c.Watch(func(subscriptions []string) { topics = subscriptions })
	c.Receive(gateway, []byte("true"), true)
	c.Receive(operating, []byte(`{"value":1}`), true)
	c.Receive(gateway, []byte("true"), true)
	c.Receive(node+"/status", []byte("true"), true)
	c.Receive("zwave/driver/status", []byte("true"), true)
	c.Receive(north, []byte(`{"act_t":"room","act_tpl":"{{ value_json.action }}","temp_stat_t":"room","temp_stat_tpl":"{{ value_json.target }}","temp_unit":"C"}`), true)
	if !slices.Contains(topics, target) {
		t.Fatal("missing heating setpoint subscription")
	}
	c.Receive(target, []byte(`{"value":68}`), true)
	c.Receive("room", []byte(`{"action":"idle","target":21.5}`), true)
	zones := c.DashboardInputs(time.Now()).Thermostats
	if zones[0].Setpoint == nil || *zones[0].Setpoint != 20 || zones[0].Temperature != nil || zones[1].Setpoint != nil {
		t.Fatalf("unexpected targets or room reading: %+v", zones)
	}
	c.Receive(target, []byte(`{"value":"unavailable"}`), false)
	c.Receive("room", []byte(`{"action":"heating"}`), false)
	zones = c.DashboardInputs(time.Now()).Thermostats
	if zones[0].Setpoint != nil || zones[0].Action != "heating" || zones[1].Setpoint == nil || *zones[1].Setpoint != 21.5 {
		t.Fatalf("unexpected active targets: %+v", zones)
	}
	c.Receive(target, []byte(`{"value":22,"unit":"°C"}`), false)
	c.Receive(node+"/status", []byte("false"), false)
	if c.DashboardInputs(time.Now()).Thermostats[0].Setpoint != nil {
		t.Fatal("offline thermostat retained a target")
	}
}

func TestDashboardReadsUnselectedInputs(t *testing.T) {
	c := New(t.TempDir(), "test", slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
		DashboardReadings: true, ThermostatUnit: "F",
	})
	const node = "zwave/Dining_Room/Downstairs_Thermostat"
	const gateway = "zwave/_CLIENTS/ZWAVE_GATEWAY-broker/status"
	c.Receive(gateway, []byte(`{"value":true}`), true)
	c.Receive(node+"/thermostat_operating_state/endpoint_0/state", []byte(`{"value":1}`), true)
	c.Receive(gateway, []byte(`{"value":true}`), true)
	c.Receive(node+"/status", []byte(`{"value":true}`), true)
	c.Receive("zwave/driver/status", []byte("true"), true)
	c.Receive(node+"/sensor_multilevel/endpoint_0/Air_temperature", []byte(`{"value":64}`), true)
	c.Receive(north, []byte(`{"act_t":"north/state","act_tpl":"{{ value_json.action }}","curr_temp_t":"north/state","curr_temp_tpl":"{{ value_json.temperature }}","temp_unit":"C"}`), true)
	c.Receive("north/state", []byte(`{"action":"idle","temperature":20}`), true)
	c.Receive(outdoor, []byte(`{"cmps":{"outside":{"p":"sensor","dev_cla":"temperature","unit_of_meas":"°C","stat_t":"outside"}}}`), true)
	c.Receive("outside", []byte("0"), false)

	status := c.Snapshot()
	if status.Settings.ZoneControl || len(status.Settings.Thermostats) != 0 || status.OutdoorTemperature != nil {
		t.Fatalf("monitoring inputs changed external control settings: %+v", status)
	}
	readings := make(map[string]InputStatus)
	for _, in := range status.Inputs {
		readings[in.ID] = in
	}
	for _, want := range []struct {
		id, action  string
		temperature float64
	}{
		{node + "/thermostat_operating_state/endpoint_0/state", "heating", 64},
		{north, "idle", 68},
		{outdoor + "#outside", "", 32},
	} {
		in := readings[want.id]
		if in.Action != want.action || in.Temperature == nil || *in.Temperature != want.temperature {
			t.Errorf("%s = %+v, want %s and %v °F", want.id, in, want.action, want.temperature)
		}
	}
	c.Receive(gateway, []byte(`{"value":false}`), false)
	for _, in := range c.Snapshot().Inputs {
		if in.ID == node+"/thermostat_operating_state/endpoint_0/state" &&
			(in.Availability != "offline" || in.Action != "" || in.Temperature != nil) {
			t.Fatalf("offline thermostat retained stale readings: %+v", in)
		}
	}
}
