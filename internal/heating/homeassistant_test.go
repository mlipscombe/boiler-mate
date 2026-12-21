package heating

import (
	"testing"
	"time"

	"github.com/mlipscombe/boiler-mate/internal/hass"
)

func TestHomeAssistantAndMQTTActIndependently(t *testing.T) {
	const zone = "climate.hallway"
	s := defaultSettings()
	s.ZoneControl = true
	s.Thermostats = []string{north, homeAssistantPrefix + zone}
	c := newTestControl(t, s)
	c.Receive(north, []byte(`{"act_t":"north/action"}`), true)
	c.Receive("north/action", []byte("idle"), false)
	c.ObserveHomeAssistant([]hass.Reading{{ID: zone, Name: "Hallway", Action: "heating",
		Available: true, HasValue: true, Value: 21, Unit: "°C", At: time.Now()}})
	c.boiler = "OFF"
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("Home Assistant demand = %+v, want start", got)
	}
	c.Disconnected()
	if got := nextAt(c, time.Now()); got.key != Start {
		t.Fatalf("MQTT disconnect interrupted Home Assistant demand: %+v", got)
	}
	c.boiler = "ON"
	c.ObserveHomeAssistant([]hass.Reading{{ID: zone}})
	now := time.Now()
	if got := nextAt(c, now.Add(time.Minute)); got.key != "" {
		t.Fatalf("Home Assistant disconnect bypassed dropout grace: %+v", got)
	}
	c.Receive(north, []byte(`{"act_t":"north/action"}`), true)
	c.Receive("north/action", []byte("heating"), false)
	if got := nextAt(c, now.Add(3*time.Minute)); got.key != "" {
		t.Fatalf("Home Assistant disconnect overrode MQTT demand: %+v", got)
	}
	c.Receive("north/action", []byte("idle"), false)
	if got := nextAt(c, now.Add(3*time.Minute)); got.key != "" {
		t.Fatalf("issued %+v while Home Assistant was still offline", got)
	}
}

func TestHomeAssistantRecoveryRequiresFreshStableDemand(t *testing.T) {
	const zone = "climate.hallway"
	s := defaultSettings()
	s.ZoneControl, s.Thermostats, s.DropoutSeconds = true, []string{homeAssistantPrefix + zone}, 5
	c := newTestControl(t, s)
	c.boiler = "OFF"
	report := func(at time.Time, action string) {
		c.observeHomeAssistant([]hass.Reading{{ID: zone, Available: action != "", Action: action, At: at}}, at)
	}
	now := time.Now()
	report(now, "heating")
	if got := nextAt(c, now.Add(3*hass.PollInterval)); got.key != "" {
		t.Fatalf("issued %+v from an expired Home Assistant poll", got)
	}
	recovered := now.Add(4 * hass.PollInterval)
	report(recovered, "heating")
	if got := nextAt(c, recovered.Add(hass.PollInterval)); got.key != "" {
		t.Fatalf("issued %+v on a single poll after a loss", got)
	}
	failed := recovered.Add(hass.PollInterval)
	report(failed, "")
	if got := nextAt(c, failed.Add(3*hass.PollInterval)); got.key != "" {
		t.Fatalf("issued %+v after Home Assistant dropped out again", got)
	}
	recovered = failed.Add(4 * hass.PollInterval)
	for i := range 4 {
		report(recovered.Add(time.Duration(i)*hass.PollInterval), "heating")
	}
	if got := nextAt(c, recovered.Add(3*hass.PollInterval)); got.key != Start {
		t.Fatalf("stable Home Assistant demand = %+v, want start", got)
	}
}
