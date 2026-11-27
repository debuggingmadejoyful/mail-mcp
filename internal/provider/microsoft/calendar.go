package microsoft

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

const (
	graphTime           = "2006-01-02T15:04:05"
	eventFields         = "id,subject,bodyPreview,start,end,isAllDay,location,organizer,attendees,responseStatus,isCancelled,showAs,onlineMeeting,onlineMeetingUrl,webLink,type"
	maxDescriptionChars = 4000
)

type dateTimeZone struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

type attendee struct {
	Type         string `json:"type,omitempty"`
	EmailAddress struct {
		Name    string `json:"name,omitempty"`
		Address string `json:"address"`
	} `json:"emailAddress"`
	Status *struct {
		Response string `json:"response"`
	} `json:"status,omitempty"`
}

type event struct {
	ID          string        `json:"id"`
	Subject     string        `json:"subject"`
	BodyPreview string        `json:"bodyPreview"`
	Body        *itemBody     `json:"body"`
	Start       *dateTimeZone `json:"start"`
	End         *dateTimeZone `json:"end"`
	IsAllDay    bool          `json:"isAllDay"`
	IsCancelled bool          `json:"isCancelled"`
	ShowAs      string        `json:"showAs"`
	Type        string        `json:"type"`
	WebLink     string        `json:"webLink"`
	Location    struct {
		DisplayName string `json:"displayName"`
	} `json:"location"`
	Organizer      *recipient `json:"organizer"`
	Attendees      []attendee `json:"attendees"`
	ResponseStatus struct {
		Response string `json:"response"`
	} `json:"responseStatus"`
	OnlineMeetingURL string `json:"onlineMeetingUrl"`
	OnlineMeeting    *struct {
		JoinURL string `json:"joinUrl"`
	} `json:"onlineMeeting"`
}

func response(status string) string {
	switch status {
	case "accepted", "organizer":
		return provider.ResponseAccepted
	case "declined":
		return provider.ResponseDeclined
	case "tentativelyAccepted":
		return provider.ResponseTentative
	}
	return provider.ResponseNone
}

func eventsPath(calendarID string) string {
	if calendarID == "" {
		return "/me"
	}
	return "/me/calendars/" + url.PathEscape(calendarID)
}

func moment(value *dateTimeZone, allDay bool) string {
	if value == nil {
		return ""
	}
	trimmed := value.DateTime
	if dot := strings.Index(trimmed, "."); dot >= 0 {
		trimmed = trimmed[:dot]
	}
	parsed, err := time.Parse(graphTime, trimmed)
	if err != nil {
		return value.DateTime
	}
	if allDay {
		return parsed.Format("2006-01-02")
	}
	return parsed.UTC().Format(time.RFC3339)
}

func (c *Client) event(calendarID string, e event) provider.Event {
	out := provider.Event{
		ID:          e.ID,
		CalendarID:  calendarID,
		Title:       e.Subject,
		Start:       moment(e.Start, e.IsAllDay),
		End:         moment(e.End, e.IsAllDay),
		AllDay:      e.IsAllDay,
		Location:    e.Location.DisplayName,
		Description: mailtext.Tidy(e.BodyPreview),
		Cancelled:   e.IsCancelled,
		ShowAs:      provider.ShowBusy,
		MeetingURL:  e.OnlineMeetingURL,
		WebLink:     e.WebLink,
		Recurring:   e.Type == "occurrence" || e.Type == "exception" || e.Type == "seriesMaster",
		MyResponse:  response(e.ResponseStatus.Response),
	}
	if e.ShowAs == "free" {
		out.ShowAs = provider.ShowFree
	}
	if e.Body != nil {
		description := e.Body.Content
		if strings.EqualFold(e.Body.ContentType, "html") {
			description = mailtext.FromHTML(description)
		}
		description = mailtext.Tidy(description)
		if runes := []rune(description); len(runes) > maxDescriptionChars {
			description = string(runes[:maxDescriptionChars])
		}
		out.Description = description
	}
	if out.MeetingURL == "" && e.OnlineMeeting != nil {
		out.MeetingURL = e.OnlineMeeting.JoinURL
	}
	if e.Organizer != nil && e.Organizer.EmailAddress.Address != "" {
		organizer := address(*e.Organizer)
		out.Organizer = &organizer
	}
	for _, a := range e.Attendees {
		if a.Type == "resource" {
			continue
		}
		entry := provider.Attendee{Address: provider.Address{Name: a.EmailAddress.Name, Email: strings.ToLower(a.EmailAddress.Address)}, Response: provider.ResponseNone}
		if a.Status != nil {
			entry.Response = response(a.Status.Response)
		}
		out.Attendees = append(out.Attendees, entry)
	}
	return out
}

func (c *Client) ListCalendars(ctx context.Context) ([]provider.Calendar, error) {
	var listing struct {
		Value []struct {
			ID                string `json:"id"`
			Name              string `json:"name"`
			IsDefaultCalendar bool   `json:"isDefaultCalendar"`
			CanEdit           bool   `json:"canEdit"`
		} `json:"value"`
	}
	if err := c.graph.Do(ctx, http.MethodGet, "/me/calendars", url.Values{"$top": {"100"}}, nil, &listing); err != nil {
		return nil, err
	}
	out := make([]provider.Calendar, 0, len(listing.Value))
	for _, item := range listing.Value {
		out = append(out, provider.Calendar{ID: item.ID, Name: item.Name, Primary: item.IsDefaultCalendar, ReadOnly: !item.CanEdit})
	}
	return out, nil
}

func matches(e provider.Event, text string) bool {
	needle := strings.ToLower(text)
	for _, field := range []string{e.Title, e.Description, e.Location} {
		if strings.Contains(strings.ToLower(field), needle) {
			return true
		}
	}
	return false
}

func (c *Client) ListEvents(ctx context.Context, q provider.EventQuery) ([]provider.Event, error) {
	top := q.Limit
	if q.Text != "" && top < 200 {
		top = 200
	}
	params := url.Values{
		"startDateTime": {q.From.UTC().Format(time.RFC3339)},
		"endDateTime":   {q.To.UTC().Format(time.RFC3339)},
		"$orderby":      {"start/dateTime"},
		"$top":          {strconv.Itoa(top)},
		"$select":       {eventFields},
	}
	var listing struct {
		Value []event `json:"value"`
	}
	if err := c.graph.Do(ctx, http.MethodGet, eventsPath(q.CalendarID)+"/calendarView", params, nil, &listing); err != nil {
		return nil, err
	}
	out := make([]provider.Event, 0, len(listing.Value))
	for _, e := range listing.Value {
		converted := c.event(q.CalendarID, e)
		if q.Text != "" && !matches(converted, q.Text) {
			continue
		}
		if len(out) == q.Limit {
			break
		}
		out = append(out, converted)
	}
	return out, nil
}

func (c *Client) GetEvent(ctx context.Context, calendarID, eventID string) (provider.Event, error) {
	var e event
	if err := c.graph.Do(ctx, http.MethodGet, "/me/events/"+url.PathEscape(eventID), url.Values{"$select": {eventFields + ",body"}}, nil, &e); err != nil {
		return provider.Event{}, err
	}
	return c.event(calendarID, e), nil
}

func toMoment(t provider.EventTime) dateTimeZone {
	if t.AllDay() {
		return dateTimeZone{DateTime: t.Date + "T00:00:00", TimeZone: "UTC"}
	}
	return dateTimeZone{DateTime: t.Time.UTC().Format(graphTime), TimeZone: "UTC"}
}

func toEvent(in provider.EventInput) map[string]any {
	body := map[string]any{}
	if in.Title != nil {
		body["subject"] = *in.Title
	}
	if in.Location != nil {
		body["location"] = map[string]string{"displayName": *in.Location}
	}
	if in.Description != nil {
		body["body"] = itemBody{ContentType: "Text", Content: *in.Description}
	}
	if in.Start != nil {
		body["start"] = toMoment(*in.Start)
		body["isAllDay"] = in.Start.AllDay()
	}
	if in.End != nil {
		body["end"] = toMoment(*in.End)
	}
	if in.Attendees != nil {
		list := make([]attendee, 0, len(*in.Attendees))
		for _, a := range *in.Attendees {
			entry := attendee{Type: "required"}
			entry.EmailAddress.Name, entry.EmailAddress.Address = a.Name, a.Email
			list = append(list, entry)
		}
		body["attendees"] = list
	}
	if in.ShowAs != nil {
		body["showAs"] = *in.ShowAs
	}
	return body
}

func (c *Client) CreateEvent(ctx context.Context, calendarID string, in provider.EventInput) (provider.Event, error) {
	var created event
	if err := c.graph.Do(ctx, http.MethodPost, eventsPath(calendarID)+"/events", nil, toEvent(in), &created); err != nil {
		return provider.Event{}, err
	}
	return c.event(calendarID, created), nil
}

func (c *Client) UpdateEvent(ctx context.Context, calendarID, eventID string, in provider.EventInput) (provider.Event, error) {
	var updated event
	if err := c.graph.Do(ctx, http.MethodPatch, "/me/events/"+url.PathEscape(eventID), nil, toEvent(in), &updated); err != nil {
		return provider.Event{}, err
	}
	return c.event(calendarID, updated), nil
}

func (c *Client) DeleteEvent(ctx context.Context, calendarID, eventID string, notify bool) error {
	return c.graph.Do(ctx, http.MethodDelete, "/me/events/"+url.PathEscape(eventID), nil, nil, nil)
}

func (c *Client) RespondToEvent(ctx context.Context, calendarID, eventID, answer, comment string) error {
	actions := map[string]string{
		provider.ResponseAccepted:  "accept",
		provider.ResponseDeclined:  "decline",
		provider.ResponseTentative: "tentativelyAccept",
	}
	action, ok := actions[answer]
	if !ok {
		return fmt.Errorf("unknown response %q", answer)
	}
	body := map[string]any{"comment": comment, "sendResponse": true}
	return c.graph.Do(ctx, http.MethodPost, "/me/events/"+url.PathEscape(eventID)+"/"+action, nil, body, nil)
}
