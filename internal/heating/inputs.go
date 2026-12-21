package heating

import (
	"encoding/json"
	"slices"
	"time"
)

type input struct {
	spec           inputSpec
	polledStatus   string
	availability   []string
	latest         string
	at             time.Time
	action         string
	actionAt       time.Time
	actionLive     bool
	actionSourceAt time.Time
	celsius        float64
	setpoint       *float64
}

type inputRecovery struct {
	seen, missing bool
	recoveredAt   time.Time
}

// A previously usable input must remain available through the grace period
// before it can influence a new automatic command.
func (r *inputRecovery) ready(now time.Time, known bool, grace time.Duration) bool {
	if !known {
		r.missing = r.seen
		r.recoveredAt = time.Time{}
		return false
	}
	if r.missing {
		r.recoveredAt = now
	}
	r.seen, r.missing = true, false
	return r.recoveredAt.IsZero() || now.Sub(r.recoveredAt) >= grace
}

func newInput(spec inputSpec) *input {
	return &input{spec: spec, availability: make([]string, len(spec.Availability))}
}

func (in *input) recoveryGrace(grace time.Duration) time.Duration {
	if in != nil && in.polledStatus != "" {
		// A single successful poll must expire before it can qualify on its own.
		return max(grace, in.spec.ExpireAfter)
	}
	return grace
}

func (in *input) availabilityState() string {
	if in == nil || in.spec.Problem != "" {
		return ""
	}
	if in.polledStatus != "" {
		return in.polledStatus
	}
	if len(in.availability) == 0 {
		return "online"
	}
	switch in.spec.Mode {
	case "all":
		if slices.Contains(in.availability, "offline") {
			return "offline"
		}
		if !slices.Contains(in.availability, "") {
			return "online"
		}
	case "any":
		if slices.Contains(in.availability, "online") {
			return "online"
		}
		if !slices.Contains(in.availability, "") {
			return "offline"
		}
	default:
		return in.latest
	}
	return ""
}

func (in *input) receive(topic string, payload []byte, retained bool, now time.Time) {
	previous := in.availabilityState()
	for i, source := range in.spec.Availability {
		if source.Topic != topic {
			continue
		}
		value, ok := source.value(payload)
		if !ok {
			continue
		}
		switch value {
		case source.Online:
			in.availability[i], in.latest = "online", "online"
		case source.Offline:
			in.availability[i], in.latest = "offline", "offline"
		}
	}
	current := in.availabilityState()
	if previous != "offline" && current == "offline" {
		in.setpoint = nil
		in.at, in.action = time.Time{}, ""
		in.actionAt, in.actionLive = time.Time{}, false
		in.actionSourceAt = time.Time{}
	}
	if retained && current == "offline" {
		return
	}
	source := in.spec.Value
	if in.spec.Kind == thermostat {
		if source.Topic == topic {
			if value, ok := source.value(payload); ok {
				state, valid := actionValue(source, value)
				if in.spec.ZWave {
					state, valid = zwaveAction(value)
				}
				if valid {
					if state != in.action || !retained {
						in.actionAt, in.actionLive = now, !retained
						if in.spec.ZWave {
							var report struct {
								Time int64 `json:"time"`
							}
							in.actionSourceAt = time.Time{}
							if json.Unmarshal(payload, &report) == nil && report.Time >= 1_000_000_000_000 {
								in.actionSourceAt = time.UnixMilli(report.Time)
							}
						}
					}
					in.action = state
				}
			}
		}
		if target := in.spec.Setpoint; target.Topic == topic && topic != "" {
			if value, ok := target.value(payload); ok || len(payload) == 0 {
				in.setpoint = nil
				if temp, valid := temperatureValue(in.temperatureUnit(payload), value); valid {
					in.setpoint = &temp
				}
			}
		}
		source = in.spec.RoomTemperature
	}
	if source.Topic != topic {
		return
	}
	value, ok := source.value(payload)
	if !ok {
		return
	}
	if celsius, ok := temperatureValue(in.temperatureUnit(payload), value); ok {
		in.celsius, in.at = celsius, now
	} else if value == "None" || value == "null" || value == "unavailable" || value == "unknown" || value == "" {
		in.at = time.Time{}
	}
}

func (in *input) temperatureUnit(payload []byte) string {
	unit := in.spec.Unit
	if in.spec.ZWave {
		var message struct {
			Unit     string `json:"unit"`
			Metadata struct {
				Unit string `json:"unit"`
			} `json:"metadata"`
		}
		if json.Unmarshal(payload, &message) == nil {
			for _, reported := range []string{message.Unit, message.Metadata.Unit} {
				if reported == "°C" || reported == "°F" {
					unit = reported
					break
				}
			}
		}
	}
	return unit
}

func (in *input) currentAction(now time.Time) string {
	if in.availabilityState() != "online" || in.spec.ExpireAfter > 0 && now.Sub(in.actionAt) >= in.spec.ExpireAfter {
		return ""
	}
	return in.action
}

func (in *input) currentTemperature(now time.Time, timeout time.Duration) (float64, bool) {
	if in.availabilityState() != "online" || in.at.IsZero() {
		return 0, false
	}
	if in.spec.ExpireAfter > 0 && (timeout == 0 || in.spec.ExpireAfter < timeout) {
		timeout = in.spec.ExpireAfter
	}
	return in.celsius, timeout == 0 || now.Sub(in.at) < timeout
}
