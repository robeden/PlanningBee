package pco

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const pageSize = "100"

// Room is a Calendar resource of kind "Room".
type Room struct {
	ID   string
	Name string
}

// Rooms returns every room resource.
func (c *Client) Rooms(ctx context.Context) ([]Room, error) {
	type attrs struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	rs, _, err := listAll[attrs](ctx, c, "calendar/v2/resources",
		url.Values{"where[kind]": {"Room"}, "per_page": {pageSize}})
	if err != nil {
		return nil, err
	}
	var out []Room
	for _, r := range rs {
		if r.Attributes.Kind == "Room" {
			out = append(out, Room{ID: r.ID, Name: r.Attributes.Name})
		}
	}
	return out, nil
}

// Booking is one booking of a room for one event instance.
type Booking struct {
	ID         string
	InstanceID string
	Event      string
	// Start and End span the booking and all of the instance's event times
	// (which include any setup and teardown).
	Start, End time.Time
	// EventEnd is End without teardown: when the instance has a teardown
	// time (see IsTeardown), the latest end of its other event times;
	// otherwise End.
	EventEnd time.Time
	AllDay   bool
	Tags     []string
	// Canceled is set when the event instance has been canceled. Approval
	// status is deliberately not read: every booking on the calendar counts.
	Canceled bool
}

// Bookings returns the bookings of a room that overlap [from, to), with
// their event instance details, including canceled ones (see Canceled).
func (c *Client) Bookings(ctx context.Context, roomID string, from, to time.Time) ([]Booking, error) {
	type bookingAttrs struct {
		StartsAt time.Time `json:"starts_at"`
		EndsAt   time.Time `json:"ends_at"`
	}
	q := url.Values{
		"where[ends_at][gt]":   {from.UTC().Format(time.RFC3339)},
		"where[starts_at][lt]": {to.UTC().Format(time.RFC3339)},
		"per_page":             {pageSize},
	}
	rs, _, err := listAll[bookingAttrs](ctx, c, pathFor("resources", roomID, "resource_bookings"), q)
	if err != nil {
		return nil, err
	}
	instances := map[string]*instance{}
	var out []Booking
	for _, r := range rs {
		b := Booking{ID: r.ID, Start: r.Attributes.StartsAt, End: r.Attributes.EndsAt}
		refs := r.Relationships["event_instance"].refs()
		if len(refs) == 0 {
			return nil, fmt.Errorf("pco: booking %s has no event instance", r.ID)
		}
		b.InstanceID = refs[0].ID
		inst, ok := instances[b.InstanceID]
		if !ok {
			if inst, err = c.instance(ctx, b.InstanceID); err != nil {
				return nil, err
			}
			instances[b.InstanceID] = inst
		}
		b.Event, b.AllDay, b.Tags = inst.name, inst.allDay, inst.tags
		b.Canceled = inst.canceled
		for _, t := range inst.times {
			if t.start.Before(b.Start) {
				b.Start = t.start
			}
			if t.end.After(b.End) {
				b.End = t.end
			}
		}
		b.EventEnd = b.End
		if inst.hasTeardown {
			// Up to the end of the other times; with only teardown, the
			// event has no time of its own.
			b.EventEnd = inst.eventEnd
			if b.EventEnd.After(b.End) {
				b.EventEnd = b.End
			}
			if b.EventEnd.Before(b.Start) {
				b.EventEnd = b.Start
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// IsTeardown reports whether an event time is teardown, by its name:
// "Teardown" or "Tear down" (any case, "-" or "_" allowed), as Planning
// Center names the teardown time it adds to an event's schedule.
func IsTeardown(name string) bool {
	n := strings.NewReplacer(" ", "", "-", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(name)))
	return n == "teardown"
}

type span struct{ start, end time.Time }

type instance struct {
	name     string
	allDay   bool
	canceled bool
	tags     []string
	times    []span
	// eventEnd is the latest end of the event times that aren't teardown,
	// and hasTeardown whether there is a teardown time.
	eventEnd    time.Time
	hasTeardown bool
}

// instance fetches an event instance with its event, times and tags.
func (c *Client) instance(ctx context.Context, id string) (*instance, error) {
	u := c.resolve(pathFor("event_instances", id), url.Values{"include": {"event,event_times,tags"}})
	body, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Data struct {
			Attributes struct {
				Name     string    `json:"name"`
				AllDay   bool      `json:"all_day_event"`
				Canceled bool      `json:"canceled"`
				StartsAt time.Time `json:"starts_at"`
				EndsAt   time.Time `json:"ends_at"`
			} `json:"attributes"`
			Relationships map[string]relationship `json:"relationships"`
		} `json:"data"`
		Included []included `json:"included"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("pco: decoding event instance %s: %w", id, err)
	}
	a := doc.Data.Attributes
	inst := &instance{name: a.Name, allDay: a.AllDay, canceled: a.Canceled}
	if !a.StartsAt.IsZero() && a.EndsAt.After(a.StartsAt) {
		inst.times = append(inst.times, span{a.StartsAt, a.EndsAt})
	}
	for _, r := range doc.Included {
		switch r.Type {
		case "Event":
			var e struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(r.Attributes, &e) == nil && inst.name == "" {
				inst.name = e.Name
			}
		case "EventTime":
			var t struct {
				Name     string    `json:"name"`
				StartsAt time.Time `json:"starts_at"`
				EndsAt   time.Time `json:"ends_at"`
			}
			if json.Unmarshal(r.Attributes, &t) == nil && !t.StartsAt.IsZero() && t.EndsAt.After(t.StartsAt) {
				inst.times = append(inst.times, span{t.StartsAt, t.EndsAt})
				if IsTeardown(t.Name) {
					inst.hasTeardown = true
				} else if t.EndsAt.After(inst.eventEnd) {
					inst.eventEnd = t.EndsAt
				}
			}
		case "Tag":
			var t struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(r.Attributes, &t) == nil && t.Name != "" {
				inst.tags = append(inst.tags, t.Name)
			}
		}
	}
	return inst, nil
}

// pathFor joins Calendar API path segments, escaping each.
func pathFor(parts ...string) string {
	esc := make([]string, len(parts))
	for i, p := range parts {
		esc[i] = url.PathEscape(p)
	}
	return "calendar/v2/" + strings.Join(esc, "/")
}
