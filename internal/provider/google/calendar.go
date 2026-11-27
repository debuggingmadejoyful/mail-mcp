package google

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dovijoel/mail-mcp/internal/mailtext"
	"github.com/dovijoel/mail-mcp/internal/provider"
)

const maxDescriptionChars = 4000

type eventTime struct {
	DateTime string `json:"dateTime,omitempty"`
	Date     string `json:"date,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

type person struct {
	Email          string `json:"email,omitempty"`
	DisplayName    string `json:"displayName,omitempty"`
	ResponseStatus string `json:"responseStatus,omitempty"`
	Comment        string `json:"comment,omitempty"`
	Self           bool   `json:"self,omitempty"`
	Organizer      bool   `json:"organizer,omitempty"`
	Resource       bool   `json:"resource,omitempty"`
	Optional       bool   `json:"optional,omitempty"`
}

type event struct {
	ID               string     `json:"id,omitempty"`
	Status           string     `json:"status,omitempty"`
	Summary          string     `json:"summary,omitempty"`
	Description      string     `json:"description,omitempty"`
	Location         string     `json:"location,omitempty"`
	HTMLLink         string     `json:"htmlLink,omitempty"`
	HangoutLink      string     `json:"hangoutLink,omitempty"`
	Transparency     string     `json:"transparency,omitempty"`
	RecurringEventID string     `json:"recurringEventId,omitempty"`
	Start            *eventTime `json:"start,omitempty"`
	End              *eventTime `json:"end,omitempty"`
	Organizer        *person    `json:"organizer,omitempty"`
	Attendees        []person   `json:"attendees,omitempty"`
	ConferenceData   *struct {
		EntryPoints []struct {
			EntryPointType string `json:"entryPointType"`
			URI            string `json:"uri"`
		} `json:"entryPoints"`
	} `json:"conferenceData,omitempty"`
}

func calendarPath(calendarID string) string {
	if calendarID == "" {
		calendarID = "primary"
	}
	return "/calendars/" + url.PathEscape(calendarID)
}

func response(status string) string {
	switch status {
	case "accepted":
		return provider.ResponseAccepted
	case "declined":
		return provider.ResponseDeclined
	case "tentative":
		return provider.ResponseTentative
	}
	return provider.ResponseNone
}

func (t *eventTime) value() (string, bool) {
	if t == nil {
		return "", false
	}
	if t.Date != "" {
		return t.Date, true
	}
	return t.DateTime, false
}

func (c *Client) event(calendarID string, e event) provider.Event {
	out := provider.Event{
		ID:         e.ID,
		CalendarID: calendarID,
		Title:      e.Summary,
		Location:   e.Location,
		Cancelled:  e.Status == "cancelled",
		ShowAs:     provider.ShowBusy,
		MeetingURL: e.HangoutLink,
		WebLink:    e.HTMLLink,
		Recurring:  e.RecurringEventID != "",
	}
	out.Start, out.AllDay = e.Start.value()
	out.End, _ = e.End.value()
	if e.Transparency == "transparent" {
		out.ShowAs = provider.ShowFree
	}
	description := e.Description
	if strings.Contains(description, "<") {
		description = mailtext.FromHTML(description)
	}
	if runes := []rune(description); len(runes) > maxDescriptionChars {
		description = string(runes[:maxDescriptionChars])
	}
	out.Description = description
	if e.Organizer != nil && e.Organizer.Email != "" {
		out.Organizer = &provider.Address{Name: e.Organizer.DisplayName, Email: strings.ToLower(e.Organizer.Email)}
	}
	for _, a := range e.Attendees {
		if a.Resource {
			continue
		}
		out.Attendees = append(out.Attendees, provider.Attendee{
			Address:  provider.Address{Name: a.DisplayName, Email: strings.ToLower(a.Email)},
			Response: response(a.ResponseStatus),
		})
		if a.Self {
			out.MyResponse = response(a.ResponseStatus)
		}
	}
	if out.MeetingURL == "" && e.ConferenceData != nil {
		for _, entry := range e.ConferenceData.EntryPoints {
			if entry.EntryPointType == "video" {
				out.MeetingURL = entry.URI
			}
		}
	}
	return out
}

func (c *Client) ListCalendars(ctx context.Context) ([]provider.Calendar, error) {
	var listing struct {
		Items []struct {
			ID              string `json:"id"`
			Summary         string `json:"summary"`
			SummaryOverride string `json:"summaryOverride"`
			Primary         bool   `json:"primary"`
			AccessRole      string `json:"accessRole"`
			TimeZone        string `json:"timeZone"`
		} `json:"items"`
	}
	if err := c.calendar.Do(ctx, http.MethodGet, "/users/me/calendarList", url.Values{"maxResults": {"250"}}, nil, &listing); err != nil {
		return nil, err
	}
	out := make([]provider.Calendar, 0, len(listing.Items))
	for _, item := range listing.Items {
		name := item.SummaryOverride
		if name == "" {
			name = item.Summary
		}
		out = append(out, provider.Calendar{
			ID:       item.ID,
			Name:     name,
			Primary:  item.Primary,
			ReadOnly: item.AccessRole == "reader" || item.AccessRole == "freeBusyReader",
			TimeZone: item.TimeZone,
		})
	}
	return out, nil
}

func (c *Client) ListEvents(ctx context.Context, q provider.EventQuery) ([]provider.Event, error) {
	params := url.Values{
		"timeMin":      {q.From.UTC().Format(time.RFC3339)},
		"timeMax":      {q.To.UTC().Format(time.RFC3339)},
		"singleEvents": {"true"},
		"orderBy":      {"startTime"},
		"maxResults":   {strconv.Itoa(q.Limit)},
	}
	if q.Text != "" {
		params.Set("q", q.Text)
	}
	var listing struct {
		Items []event `json:"items"`
	}
	if err := c.calendar.Do(ctx, http.MethodGet, calendarPath(q.CalendarID)+"/events", params, nil, &listing); err != nil {
		return nil, err
	}
	out := make([]provider.Event, 0, len(listing.Items))
	for _, e := range listing.Items {
		out = append(out, c.event(q.CalendarID, e))
	}
	return out, nil
}

func (c *Client) GetEvent(ctx context.Context, calendarID, eventID string) (provider.Event, error) {
	var e event
	if err := c.calendar.Do(ctx, http.MethodGet, calendarPath(calendarID)+"/events/"+url.PathEscape(eventID), nil, nil, &e); err != nil {
		return provider.Event{}, err
	}
	return c.event(calendarID, e), nil
}

func toEventTime(t *provider.EventTime) *eventTime {
	if t == nil {
		return nil
	}
	if t.AllDay() {
		return &eventTime{Date: t.Date}
	}
	return &eventTime{DateTime: t.Time.Format(time.RFC3339)}
}

func toEvent(in provider.EventInput) map[string]any {
	body := map[string]any{}
	if in.Title != nil {
		body["summary"] = *in.Title
	}
	if in.Location != nil {
		body["location"] = *in.Location
	}
	if in.Description != nil {
		body["description"] = *in.Description
	}
	if start := toEventTime(in.Start); start != nil {
		body["start"] = start
	}
	if end := toEventTime(in.End); end != nil {
		body["end"] = end
	}
	if in.Attendees != nil {
		attendees := make([]person, 0, len(*in.Attendees))
		for _, a := range *in.Attendees {
			attendees = append(attendees, person{Email: a.Email, DisplayName: a.Name})
		}
		body["attendees"] = attendees
	}
	if in.ShowAs != nil {
		body["transparency"] = "opaque"
		if *in.ShowAs == provider.ShowFree {
			body["transparency"] = "transparent"
		}
	}
	return body
}

func sendUpdates(notify bool) url.Values {
	if notify {
		return url.Values{"sendUpdates": {"all"}}
	}
	return url.Values{"sendUpdates": {"none"}}
}

func (c *Client) CreateEvent(ctx context.Context, calendarID string, in provider.EventInput) (provider.Event, error) {
	var created event
	if err := c.calendar.Do(ctx, http.MethodPost, calendarPath(calendarID)+"/events", sendUpdates(in.Notify), toEvent(in), &created); err != nil {
		return provider.Event{}, err
	}
	return c.event(calendarID, created), nil
}

func (c *Client) UpdateEvent(ctx context.Context, calendarID, eventID string, in provider.EventInput) (provider.Event, error) {
	var updated event
	path := calendarPath(calendarID) + "/events/" + url.PathEscape(eventID)
	if err := c.calendar.Do(ctx, http.MethodPatch, path, sendUpdates(in.Notify), toEvent(in), &updated); err != nil {
		return provider.Event{}, err
	}
	return c.event(calendarID, updated), nil
}

func (c *Client) DeleteEvent(ctx context.Context, calendarID, eventID string, notify bool) error {
	return c.calendar.Do(ctx, http.MethodDelete, calendarPath(calendarID)+"/events/"+url.PathEscape(eventID), sendUpdates(notify), nil, nil)
}

func (c *Client) RespondToEvent(ctx context.Context, calendarID, eventID, answer, comment string) error {
	path := calendarPath(calendarID) + "/events/" + url.PathEscape(eventID)
	var e event
	if err := c.calendar.Do(ctx, http.MethodGet, path, nil, nil, &e); err != nil {
		return err
	}
	found := false
	for i := range e.Attendees {
		if e.Attendees[i].Self {
			e.Attendees[i].ResponseStatus = answer
			e.Attendees[i].Comment = comment
			found = true
		}
	}
	if !found {
		return fmt.Errorf("this account is not an attendee of the event, so there is nothing to respond to")
	}
	return c.calendar.Do(ctx, http.MethodPatch, path, sendUpdates(true), map[string]any{"attendees": e.Attendees}, nil)
}
