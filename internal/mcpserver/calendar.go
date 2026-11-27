package mcpserver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dovijoel/mail-mcp/internal/mailtext"
	"github.com/dovijoel/mail-mcp/internal/provider"
)

const (
	defaultEventLimit = 50
	maxEventLimit     = 250
	defaultWindow     = 7 * 24 * time.Hour
	maxWindow         = 366 * 24 * time.Hour
	dateLayout        = "2006-01-02"
	listedDescription = 300
)

type listCalendarsIn struct {
	Accounts []string `json:"accounts,omitempty" jsonschema:"Labels of the accounts to list. Leave out for every connected account"`
}

type accountCalendars struct {
	Account   string              `json:"account"`
	Calendars []provider.Calendar `json:"calendars"`
}

type calendarsResult struct {
	Accounts []accountCalendars `json:"accounts"`
	Errors   []AccountError     `json:"errors,omitempty"`
}

func (s *Server) listCalendars(ctx context.Context, _ *mcp.CallToolRequest, in listCalendarsIn) (*mcp.CallToolResult, calendarsResult, error) {
	accounts, err := s.several(ctx, in.Accounts)
	if err != nil {
		return nil, calendarsResult{}, err
	}
	results := fanOut(ctx, s, accounts, func(ctx context.Context, _ Account, client provider.Provider) ([]provider.Calendar, error) {
		return client.ListCalendars(ctx)
	})
	if err := allFailed(results); err != nil {
		return nil, calendarsResult{}, err
	}
	out := calendarsResult{Accounts: []accountCalendars{}, Errors: failures(results)}
	for _, r := range results {
		if r.err == nil {
			out.Accounts = append(out.Accounts, accountCalendars{Account: r.account.Label, Calendars: r.value})
		}
	}
	return nil, out, nil
}

func window(from, to string, now time.Time) (time.Time, time.Time, error) {
	start, err := parseMoment("from", from)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, err := parseMoment("to", to)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if start.IsZero() {
		start = now
	}
	if end.IsZero() {
		end = start.Add(defaultWindow)
	}
	if !end.After(start) {
		return time.Time{}, time.Time{}, fmt.Errorf("to must be later than from")
	}
	if end.Sub(start) > maxWindow {
		return time.Time{}, time.Time{}, fmt.Errorf("the window from %s to %s is longer than a year", start.Format(dateLayout), end.Format(dateLayout))
	}
	return start, end, nil
}

type listEventsIn struct {
	Accounts   []string `json:"accounts,omitempty" jsonschema:"Labels of the accounts to read. Leave out for every connected account"`
	CalendarID string   `json:"calendar_id,omitempty" jsonschema:"A calendar id from list_calendars. Needs accounts to name exactly the account it belongs to. Leave out for each account's primary calendar"`
	From       string   `json:"from,omitempty" jsonschema:"Start of the window as a date (2026-11-25, read as midnight UTC) or a time with offset (2026-11-25T09:00:00+02:00). Defaults to now"`
	To         string   `json:"to,omitempty" jsonschema:"End of the window, in the same formats. Defaults to seven days after from"`
	Query      string   `json:"query,omitempty" jsonschema:"Only events whose title, description or location holds these words"`
	Limit      int      `json:"limit,omitempty" jsonschema:"Most events to return per account, 1 to 250 (default 50)"`
}

type foundEvent struct {
	Account string `json:"account"`
	provider.Event
}

type eventsResult struct {
	From   string         `json:"from"`
	To     string         `json:"to"`
	Events []foundEvent   `json:"events"`
	Errors []AccountError `json:"errors,omitempty"`
}

func eventStart(e provider.Event) time.Time {
	if parsed, err := time.Parse(time.RFC3339, e.Start); err == nil {
		return parsed
	}
	parsed, _ := time.Parse(dateLayout, e.Start)
	return parsed
}

func (s *Server) collectEvents(ctx context.Context, requested []string, calendarID string, from, to time.Time, text string, limit int) ([]outcome[[]provider.Event], error) {
	accounts, err := s.several(ctx, requested)
	if err != nil {
		return nil, err
	}
	if calendarID != "" && (len(requested) != 1 || len(accounts) != 1) {
		return nil, fmt.Errorf("calendar_id belongs to one account, so name exactly that account in accounts")
	}
	query := provider.EventQuery{CalendarID: calendarID, From: from, To: to, Text: strings.TrimSpace(text), Limit: limit}
	results := fanOut(ctx, s, accounts, func(ctx context.Context, _ Account, client provider.Provider) ([]provider.Event, error) {
		return client.ListEvents(ctx, query)
	})
	return results, allFailed(results)
}

func (s *Server) listEvents(ctx context.Context, _ *mcp.CallToolRequest, in listEventsIn) (*mcp.CallToolResult, eventsResult, error) {
	from, to, err := window(in.From, in.To, time.Now())
	if err != nil {
		return nil, eventsResult{}, err
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultEventLimit
	}
	if limit < 1 || limit > maxEventLimit {
		return nil, eventsResult{}, fmt.Errorf("limit must be 1 to %d, got %d", maxEventLimit, in.Limit)
	}
	results, err := s.collectEvents(ctx, in.Accounts, strings.TrimSpace(in.CalendarID), from, to, in.Query, limit)
	if err != nil {
		return nil, eventsResult{}, err
	}
	out := eventsResult{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339), Events: []foundEvent{}, Errors: failures(results)}
	for _, r := range results {
		for _, e := range r.value {
			if description := []rune(e.Description); len(description) > listedDescription {
				e.Description = string(description[:listedDescription]) + "…"
			}
			out.Events = append(out.Events, foundEvent{Account: r.account.Label, Event: e})
		}
	}
	sort.SliceStable(out.Events, func(i, j int) bool { return eventStart(out.Events[i].Event).Before(eventStart(out.Events[j].Event)) })
	return nil, out, nil
}

type getEventIn struct {
	Account    string `json:"account,omitempty" jsonschema:"Label of the account the event is in. Optional while exactly one account is connected"`
	CalendarID string `json:"calendar_id,omitempty" jsonschema:"The calendar_id the event was listed with. Leave out for the primary calendar"`
	EventID    string `json:"event_id" jsonschema:"The id of the event"`
}

type eventResult struct {
	Account string `json:"account"`
	provider.Event
}

func (s *Server) getEvent(ctx context.Context, _ *mcp.CallToolRequest, in getEventIn) (*mcp.CallToolResult, eventResult, error) {
	if strings.TrimSpace(in.EventID) == "" {
		return nil, eventResult{}, fmt.Errorf("event_id is required")
	}
	account, client, err := s.one(ctx, in.Account, false)
	if err != nil {
		return nil, eventResult{}, err
	}
	event, err := client.GetEvent(ctx, strings.TrimSpace(in.CalendarID), in.EventID)
	if err != nil {
		return nil, eventResult{}, err
	}
	return nil, eventResult{Account: account.Label, Event: event}, nil
}

type findBusyTimesIn struct {
	Accounts []string `json:"accounts,omitempty" jsonschema:"Labels of the accounts to include. Leave out for every connected account"`
	From     string   `json:"from,omitempty" jsonschema:"Start of the window as a date or a time with offset. Defaults to now"`
	To       string   `json:"to,omitempty" jsonschema:"End of the window. Defaults to seven days after from"`
}

type busyPeriod struct {
	Start    string   `json:"start"`
	End      string   `json:"end"`
	Accounts []string `json:"accounts"`
}

type allDayEvent struct {
	Account string `json:"account"`
	Title   string `json:"title"`
	Start   string `json:"start"`
	End     string `json:"end"`
}

type busyResult struct {
	From   string         `json:"from"`
	To     string         `json:"to"`
	Busy   []busyPeriod   `json:"busy"`
	AllDay []allDayEvent  `json:"all_day,omitempty"`
	Errors []AccountError `json:"errors,omitempty"`
}

type span struct {
	start    time.Time
	end      time.Time
	accounts map[string]bool
}

func mergeSpans(spans []span) []busyPeriod {
	sort.Slice(spans, func(i, j int) bool { return spans[i].start.Before(spans[j].start) })
	var merged []span
	for _, next := range spans {
		last := len(merged) - 1
		if last >= 0 && !next.start.After(merged[last].end) {
			if next.end.After(merged[last].end) {
				merged[last].end = next.end
			}
			for name := range next.accounts {
				merged[last].accounts[name] = true
			}
			continue
		}
		merged = append(merged, next)
	}
	out := make([]busyPeriod, 0, len(merged))
	for _, m := range merged {
		names := make([]string, 0, len(m.accounts))
		for name := range m.accounts {
			names = append(names, name)
		}
		sort.Strings(names)
		out = append(out, busyPeriod{Start: m.start.UTC().Format(time.RFC3339), End: m.end.UTC().Format(time.RFC3339), Accounts: names})
	}
	return out
}

func (s *Server) findBusyTimes(ctx context.Context, _ *mcp.CallToolRequest, in findBusyTimesIn) (*mcp.CallToolResult, busyResult, error) {
	from, to, err := window(in.From, in.To, time.Now())
	if err != nil {
		return nil, busyResult{}, err
	}
	results, err := s.collectEvents(ctx, in.Accounts, "", from, to, "", maxEventLimit)
	if err != nil {
		return nil, busyResult{}, err
	}
	out := busyResult{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339), Errors: failures(results)}
	var spans []span
	for _, r := range results {
		for _, e := range r.value {
			if e.Cancelled || e.ShowAs == provider.ShowFree || e.MyResponse == provider.ResponseDeclined {
				continue
			}
			if e.AllDay {
				out.AllDay = append(out.AllDay, allDayEvent{Account: r.account.Label, Title: e.Title, Start: e.Start, End: e.End})
				continue
			}
			start, startErr := time.Parse(time.RFC3339, e.Start)
			end, endErr := time.Parse(time.RFC3339, e.End)
			if startErr != nil || endErr != nil || !end.After(start) {
				continue
			}
			if start.Before(from) {
				start = from
			}
			if end.After(to) {
				end = to
			}
			spans = append(spans, span{start: start, end: end, accounts: map[string]bool{r.account.Label: true}})
		}
	}
	out.Busy = mergeSpans(spans)
	return nil, out, nil
}

func parseEventTime(field, value string) (*provider.EventTime, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return &provider.EventTime{Time: parsed}, nil
	}
	if _, err := time.Parse(dateLayout, value); err == nil {
		return &provider.EventTime{Date: value}, nil
	}
	return nil, fmt.Errorf("%s must be a time with an offset such as 2026-11-25T09:00:00+02:00, or a date such as 2026-11-25 for an all-day event, got %q", field, value)
}

func checkTimes(start, end *provider.EventTime) error {
	if start == nil || end == nil {
		return nil
	}
	if start.AllDay() != end.AllDay() {
		return fmt.Errorf("start and end must both be dates or both be times")
	}
	if start.AllDay() {
		first, _ := time.Parse(dateLayout, start.Date)
		last, _ := time.Parse(dateLayout, end.Date)
		if last.Before(first) {
			return fmt.Errorf("end must not be before start")
		}
		if last.Equal(first) {
			end.Date = first.AddDate(0, 0, 1).Format(dateLayout)
		}
		return nil
	}
	if !end.Time.After(start.Time) {
		return fmt.Errorf("end must be later than start")
	}
	return nil
}

type eventFieldsIn struct {
	Title           *string   `json:"title,omitempty" jsonschema:"Title of the event"`
	Start           string    `json:"start,omitempty" jsonschema:"Start as a time with offset (2026-11-25T09:00:00+02:00), or a date (2026-11-25) for an all-day event"`
	End             string    `json:"end,omitempty" jsonschema:"End in the same format as start. For an all-day event the end date is the day after the last day"`
	Location        *string   `json:"location,omitempty" jsonschema:"Where the event takes place"`
	Description     *string   `json:"description,omitempty" jsonschema:"Notes for the event, as plain text"`
	Attendees       *[]string `json:"attendees,omitempty" jsonschema:"People to invite, each an address or Name <address>"`
	ShowAs          *string   `json:"show_as,omitempty" jsonschema:"busy or free"`
	NotifyAttendees *bool     `json:"notify_attendees,omitempty" jsonschema:"Whether Google emails the attendees about this change (default true). Outlook always notifies them"`
}

func (in eventFieldsIn) input() (provider.EventInput, error) {
	start, err := parseEventTime("start", in.Start)
	if err != nil {
		return provider.EventInput{}, err
	}
	end, err := parseEventTime("end", in.End)
	if err != nil {
		return provider.EventInput{}, err
	}
	if err := checkTimes(start, end); err != nil {
		return provider.EventInput{}, err
	}
	out := provider.EventInput{Title: in.Title, Start: start, End: end, Location: in.Location, Description: in.Description, Notify: true}
	if in.NotifyAttendees != nil {
		out.Notify = *in.NotifyAttendees
	}
	if in.Attendees != nil {
		attendees, err := recipientList("attendees", *in.Attendees)
		if err != nil {
			return provider.EventInput{}, err
		}
		if attendees == nil {
			attendees = []provider.Address{}
		}
		out.Attendees = &attendees
	}
	if in.ShowAs != nil {
		show := strings.ToLower(strings.TrimSpace(*in.ShowAs))
		if show != provider.ShowBusy && show != provider.ShowFree {
			return provider.EventInput{}, fmt.Errorf("show_as must be busy or free, got %q", *in.ShowAs)
		}
		out.ShowAs = &show
	}
	return out, nil
}

type createEventIn struct {
	Account    string `json:"account" jsonschema:"Label of the account whose calendar gets the event, as returned by list_accounts"`
	CalendarID string `json:"calendar_id,omitempty" jsonschema:"A calendar id from list_calendars. Leave out for the primary calendar"`
	eventFieldsIn
}

func (s *Server) createEvent(ctx context.Context, _ *mcp.CallToolRequest, in createEventIn) (*mcp.CallToolResult, eventResult, error) {
	input, err := in.input()
	if err != nil {
		return nil, eventResult{}, err
	}
	if input.Title == nil || strings.TrimSpace(*input.Title) == "" || input.Start == nil || input.End == nil {
		return nil, eventResult{}, fmt.Errorf("title, start and end are required")
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, eventResult{}, err
	}
	event, err := client.CreateEvent(ctx, strings.TrimSpace(in.CalendarID), input)
	if err != nil {
		return nil, eventResult{}, err
	}
	return nil, eventResult{Account: account.Label, Event: event}, nil
}

type updateEventIn struct {
	Account    string `json:"account" jsonschema:"Label of the account the event is in, as returned by list_accounts"`
	CalendarID string `json:"calendar_id,omitempty" jsonschema:"The calendar_id the event was listed with. Leave out for the primary calendar"`
	EventID    string `json:"event_id" jsonschema:"The id of the event to change"`
	eventFieldsIn
}

func (s *Server) updateEvent(ctx context.Context, _ *mcp.CallToolRequest, in updateEventIn) (*mcp.CallToolResult, eventResult, error) {
	if strings.TrimSpace(in.EventID) == "" {
		return nil, eventResult{}, fmt.Errorf("event_id is required")
	}
	input, err := in.input()
	if err != nil {
		return nil, eventResult{}, err
	}
	if (input.Start == nil) != (input.End == nil) {
		return nil, eventResult{}, fmt.Errorf("give start and end together when moving an event")
	}
	if input.Title == nil && input.Start == nil && input.Location == nil && input.Description == nil && input.Attendees == nil && input.ShowAs == nil {
		return nil, eventResult{}, fmt.Errorf("say what to change: title, start and end, location, description, attendees or show_as")
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, eventResult{}, err
	}
	event, err := client.UpdateEvent(ctx, strings.TrimSpace(in.CalendarID), in.EventID, input)
	if err != nil {
		return nil, eventResult{}, err
	}
	return nil, eventResult{Account: account.Label, Event: event}, nil
}

type deleteEventIn struct {
	Account         string `json:"account" jsonschema:"Label of the account the event is in, as returned by list_accounts"`
	CalendarID      string `json:"calendar_id,omitempty" jsonschema:"The calendar_id the event was listed with. Leave out for the primary calendar"`
	EventID         string `json:"event_id" jsonschema:"The id of the event to delete"`
	NotifyAttendees *bool  `json:"notify_attendees,omitempty" jsonschema:"Whether Google emails the attendees a cancellation (default true). Outlook always notifies them"`
}

type eventActionResult struct {
	Account string `json:"account"`
	EventID string `json:"event_id"`
	Done    string `json:"done"`
}

func (s *Server) deleteEvent(ctx context.Context, _ *mcp.CallToolRequest, in deleteEventIn) (*mcp.CallToolResult, eventActionResult, error) {
	if strings.TrimSpace(in.EventID) == "" {
		return nil, eventActionResult{}, fmt.Errorf("event_id is required")
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, eventActionResult{}, err
	}
	notify := in.NotifyAttendees == nil || *in.NotifyAttendees
	if err := client.DeleteEvent(ctx, strings.TrimSpace(in.CalendarID), in.EventID, notify); err != nil {
		return nil, eventActionResult{}, err
	}
	return nil, eventActionResult{Account: account.Label, EventID: in.EventID, Done: "deleted"}, nil
}

type respondToEventIn struct {
	Account    string `json:"account" jsonschema:"Label of the account that was invited, as returned by list_accounts"`
	CalendarID string `json:"calendar_id,omitempty" jsonschema:"The calendar_id the event was listed with. Leave out for the primary calendar"`
	EventID    string `json:"event_id" jsonschema:"The id of the event"`
	Response   string `json:"response" jsonschema:"accepted, declined or tentative"`
	Comment    string `json:"comment,omitempty" jsonschema:"A note to the organiser"`
}

func (s *Server) respondToEvent(ctx context.Context, _ *mcp.CallToolRequest, in respondToEventIn) (*mcp.CallToolResult, eventActionResult, error) {
	if strings.TrimSpace(in.EventID) == "" {
		return nil, eventActionResult{}, fmt.Errorf("event_id is required")
	}
	answer := strings.ToLower(strings.TrimSpace(in.Response))
	switch answer {
	case provider.ResponseAccepted, provider.ResponseDeclined, provider.ResponseTentative:
	default:
		return nil, eventActionResult{}, fmt.Errorf("response must be accepted, declined or tentative, got %q", in.Response)
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, eventActionResult{}, err
	}
	if err := client.RespondToEvent(ctx, strings.TrimSpace(in.CalendarID), in.EventID, answer, mailtext.Tidy(in.Comment)); err != nil {
		return nil, eventActionResult{}, err
	}
	return nil, eventActionResult{Account: account.Label, EventID: in.EventID, Done: answer}, nil
}
