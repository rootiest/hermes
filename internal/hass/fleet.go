// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hass

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// FleetEntity is what one entity of a watched device says.
type FleetEntity struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"` // with its device's name, mostly
	State       string  `json:"state"`
	Reported    float64 `json:"reported"`    // last_reported, in epoch seconds; starts over when Home Assistant does
	Class       string  `json:"class"`       // its device class
	Unit        string  `json:"unit"`        // its unit of measurement
	Integration string  `json:"integration"` // the domain of the integration it comes from
	Entry       string  `json:"entry"`       // the state of that integration's config entry: loaded, setup_retry, ...
}

// FleetDevice is a device that carries a fleet label.
type FleetDevice struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Entities []FleetEntity `json:"entities"`
}

// FleetLabel is a label whose id starts with fleet_, and the ids of the devices and of the entities that carry it themselves.
type FleetLabel struct {
	Label    string   `json:"label"`
	Devices  []string `json:"devices"`
	Entities []string `json:"entities"`
}

// Fleet is every fleet label and labelled device. Start is when Home Assistant started, near enough: the oldest change of state it knows.
type Fleet struct {
	Start, Now time.Time
	Labels     []FleetLabel
	Devices    []FleetDevice
}

// fleetTemplate makes Home Assistant pick out the labelled devices itself: the lists of all devices, entities and states are megabytes, this answer a
// few kB. A label's id is made from its name when it is created (fleet-watch: fleet_watch) and stays when it is renamed.
const fleetTemplate = `{%- set ns = namespace(on=[], d=[]) -%}
{%- for l in labels()|select('match', '^fleet_')|list -%}
{%- set ns.on = ns.on + [{'label': l, 'devices': label_devices(l)|list, 'entities': label_entities(l)|list}] -%}
{%- endfor -%}
{%- for d in ns.on|map(attribute='devices')|sum(start=[])|unique -%}
{%- set e = namespace(l=[]) -%}
{%- for x in device_entities(d) -%}{%- set s = states[x] -%}{%- if s is not none -%}{%- set c = config_entry_id(x) -%}
{%- set e.l = e.l + [{'id': x, 'name': s.name|string, 'state': s.state|string|truncate(40, true, ''), 'reported': as_timestamp(s.last_reported),
'class': s.attributes.device_class|default('', true)|string, 'unit': s.attributes.unit_of_measurement|default('', true)|string, 'integration': (config_entry_attr(c, 'domain')|string if c else ''),
'entry': (config_entry_attr(c, 'state')|string if c else '')}] -%}
{%- endif -%}{%- endfor -%}
{%- set ns.d = ns.d + [{'id': d, 'name': (device_attr(d, 'name_by_user') or device_attr(d, 'name') or '')|string, 'entities': e.l}] -%}
{%- endfor -%}
{{ {'start': as_timestamp(states|map(attribute='last_changed')|min), 'now': as_timestamp(utcnow()), 'labels': ns.on, 'devices': ns.d}|to_json }}`

// Fleet asks for the devices that carry a fleet label.
func (s *Session) Fleet() (Fleet, error) {
	if _, err := s.running(); err != nil {
		return Fleet{}, err
	}
	raw, err := s.render(fleetTemplate)
	if err != nil {
		return Fleet{}, err
	}
	var r struct {
		Start   float64       `json:"start"`
		Now     float64       `json:"now"`
		Labels  []FleetLabel  `json:"labels"`
		Devices []FleetDevice `json:"devices"`
	}
	// Home Assistant sends a result that looks like JSON as the object itself; as text it is taken too.
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = json.RawMessage(text)
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Fleet{}, fmt.Errorf("the fleet's devices: %w", err)
	}
	if r.Start == 0 || r.Now == 0 {
		return Fleet{}, errors.New("the fleet's devices: the answer has no times")
	}
	return Fleet{Start: Epoch(r.Start), Now: Epoch(r.Now), Labels: r.Labels, Devices: r.Devices}, nil
}

// Epoch is the time of Home Assistant's epoch seconds, which have a fraction.
func Epoch(f float64) time.Time {
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC()
}

// render renders a template once. The command is a subscription whose first event is the result, which may come before or after the command's own
// answer; closing the session ends it.
func (s *Session) render(template string) (json.RawMessage, error) {
	s.events = map[int][]json.RawMessage{}
	defer func() { s.events = nil }()
	if _, err := s.call("render_template", map[string]any{"template": template, "report_errors": true, "timeout": 5}); err != nil {
		return nil, err
	}
	for {
		for _, ev := range s.events[s.id] {
			var e struct {
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
				Level  string          `json:"level"`
			}
			if err := json.Unmarshal(ev, &e); err != nil {
				return nil, fmt.Errorf("render_template: %w", err)
			}
			if e.Error != "" && e.Level != "WARNING" {
				return nil, &CommandError{Command: "render_template", Code: "template_error", Message: e.Error}
			}
			if e.Result != nil {
				return e.Result, nil
			}
		}
		delete(s.events, s.id)
		m, err := s.read()
		if err != nil {
			return nil, err
		}
		var id int
		if json.Unmarshal(m["id"], &id) == nil && str(m, "type") == "event" {
			s.events[id] = append(s.events[id], m["event"])
		}
	}
}

// running returns the integrations Home Assistant has loaded, or ErrStarting when it answers but is not running yet.
func (s *Session) running() ([]string, error) {
	raw, err := s.call("get_config", nil)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		State      string   `json:"state"`
		Components []string `json:"components"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("get_config: %w", err)
	}
	if cfg.State != "RUNNING" {
		return nil, ErrStarting
	}
	return cfg.Components, nil
}
