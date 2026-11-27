package google

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dovijoel/mail-mcp/internal/provider"
)

type call struct {
	method string
	path   string
	query  map[string][]string
	body   map[string]any
}

type fakeAPI struct {
	mu     sync.Mutex
	t      *testing.T
	srv    *httptest.Server
	routes map[string]any
	calls  []call
}

func newFake(t *testing.T, routes map[string]any) (*fakeAPI, *Client) {
	f := &fakeAPI{t: t, routes: routes}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.calls = append(f.calls, call{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: body})
		f.mu.Unlock()
		response, ok := f.routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 404, "message": "no route " + r.Method + " " + r.URL.Path}})
			return
		}
		json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(f.srv.Close)
	return f, NewWithBases(f.srv.Client(), "Me@Example.com", f.srv.URL+"/gmail", f.srv.URL+"/calendar")
}

func (f *fakeAPI) last(method, path string) call {
	f.t.Helper()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method && f.calls[i].path == path {
			return f.calls[i]
		}
	}
	f.t.Fatalf("no %s %s among %d calls", method, path, len(f.calls))
	return call{}
}

func b64(text string) string { return base64.URLEncoding.EncodeToString([]byte(text)) }

func headers(pairs ...string) []map[string]string {
	var out []map[string]string
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, map[string]string{"name": pairs[i], "value": pairs[i+1]})
	}
	return out
}

func TestBuildQueryTranslatesFilters(t *testing.T) {
	after := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		q    provider.MessageQuery
		want string
	}{
		{provider.MessageQuery{}, ""},
		{provider.MessageQuery{From: "alice@example.com", Subject: "quarterly report", UnreadOnly: true}, `from:alice@example.com subject:"quarterly report" is:unread`},
		{provider.MessageQuery{After: after, Before: after.Add(24 * time.Hour), HasAttachment: true, Folder: "INBOX"}, "after:1793491200 before:1793577600 has:attachment in:inbox"},
		{provider.MessageQuery{Folder: "archive", Text: "invoice"}, "-in:inbox -in:sent -in:drafts -in:chats invoice"},
		{provider.MessageQuery{Folder: "Tax Returns"}, "label:tax-returns"},
		{provider.MessageQuery{From: `a") OR (in:spam`}, `from:"a OR in:spam"`},
	}
	for _, c := range cases {
		if got := BuildQuery(c.q); got != c.want {
			t.Errorf("BuildQuery(%+v) = %q, want %q", c.q, got, c.want)
		}
	}
}

func TestSearchFetchesMetadataInListedOrder(t *testing.T) {
	message := func(id, subject, date string, labels ...string) map[string]any {
		return map[string]any{
			"id": id, "threadId": "t-" + id, "labelIds": labels, "snippet": "Tom &amp; Jerry", "internalDate": date,
			"payload": map[string]any{"headers": headers("From", "Alice <ALICE@example.com>", "To", "me@example.com, Bob <bob@example.com>", "Subject", subject)},
		}
	}
	f, client := newFake(t, map[string]any{
		"GET /gmail/users/me/messages":    map[string]any{"messages": []map[string]string{{"id": "m1"}, {"id": "m2"}}, "nextPageToken": "next"},
		"GET /gmail/users/me/messages/m1": message("m1", "First", "1793491200000", "INBOX", "UNREAD", "Label_7"),
		"GET /gmail/users/me/messages/m2": message("m2", "Second", "1793404800000", "SENT", "STARRED"),
		"GET /gmail/users/me/labels":      map[string]any{"labels": []map[string]string{{"id": "Label_7", "name": "Clients", "type": "user"}}},
	})
	page, err := client.SearchMessages(context.Background(), provider.MessageQuery{From: "alice@example.com", Folder: "trash", Limit: 5, PageToken: "prev"})
	if err != nil {
		t.Fatal(err)
	}
	listed := f.last("GET", "/gmail/users/me/messages")
	if listed.query["q"][0] != "from:alice@example.com in:trash" || listed.query["maxResults"][0] != "5" || listed.query["pageToken"][0] != "prev" || listed.query["includeSpamTrash"][0] != "true" {
		t.Fatalf("list query: %v", listed.query)
	}
	if page.NextPageToken != "next" || len(page.Messages) != 2 {
		t.Fatalf("page: %+v", page)
	}
	first := page.Messages[0]
	if first.ID != "m1" || first.ThreadID != "t-m1" || first.Subject != "First" || !first.Unread || first.Flagged {
		t.Fatalf("first: %+v", first)
	}
	if first.From.Email != "alice@example.com" || first.From.Name != "Alice" || len(first.To) != 2 || first.To[1].Email != "bob@example.com" {
		t.Fatalf("addresses: %+v %+v", first.From, first.To)
	}
	if first.Snippet != "Tom & Jerry" || strings.Join(first.Folders, ",") != "inbox,Clients" {
		t.Fatalf("snippet %q folders %v", first.Snippet, first.Folders)
	}
	if !first.Date.Equal(time.UnixMilli(1793491200000)) || !strings.Contains(first.WebLink, "authuser=me%40example.com#all/t-m1") {
		t.Fatalf("date %v link %q", first.Date, first.WebLink)
	}
	if second := page.Messages[1]; second.ID != "m2" || second.Unread || !second.Flagged || strings.Join(second.Folders, ",") != "sent" {
		t.Fatalf("second: %+v", second)
	}
}

func multipartMessage() map[string]any {
	return map[string]any{
		"id": "m1", "threadId": "t1", "labelIds": []string{"INBOX"}, "internalDate": "1793491200000",
		"payload": map[string]any{
			"mimeType": "multipart/mixed",
			"headers":  headers("From", "alice@example.com", "Subject", "Report", "Bcc", "hidden@example.com"),
			"parts": []map[string]any{
				{"partId": "0", "mimeType": "multipart/alternative", "parts": []map[string]any{
					{"partId": "0.0", "mimeType": "text/html", "body": map[string]any{"data": b64("<p>Hello <b>there</b></p><script>x()</script>")}},
				}},
				{"partId": "1", "mimeType": "application/pdf", "filename": "report.pdf", "headers": headers("Content-Disposition", "attachment; filename=report.pdf"), "body": map[string]any{"attachmentId": "volatile-id", "size": 1234}},
				{"partId": "2", "mimeType": "image/png", "filename": "logo.png", "headers": headers("Content-Disposition", "inline", "Content-ID", "<logo>"), "body": map[string]any{"attachmentId": "volatile-2", "size": 10}},
			},
		},
	}
}

func TestGetMessageFallsBackToHTMLAndListsAttachmentsByPart(t *testing.T) {
	_, client := newFake(t, map[string]any{"GET /gmail/users/me/messages/m1": multipartMessage()})
	message, err := client.GetMessage(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if message.Body != "Hello there" {
		t.Fatalf("body %q", message.Body)
	}
	if len(message.Attachments) != 2 || message.Attachments[0].ID != "1" || message.Attachments[0].Name != "report.pdf" || message.Attachments[0].Size != 1234 || message.Attachments[0].Inline {
		t.Fatalf("attachments: %+v", message.Attachments)
	}
	if !message.Attachments[1].Inline || !message.HasAttachments {
		t.Fatalf("inline flag or has_attachments wrong: %+v", message)
	}
	if len(message.Bcc) != 1 || message.Bcc[0].Email != "hidden@example.com" {
		t.Fatalf("bcc: %+v", message.Bcc)
	}
}

func TestGetMessagePrefersPlainText(t *testing.T) {
	_, client := newFake(t, map[string]any{"GET /gmail/users/me/messages/m1": map[string]any{
		"id": "m1", "payload": map[string]any{"mimeType": "multipart/alternative", "parts": []map[string]any{
			{"partId": "0", "mimeType": "text/plain", "body": map[string]any{"data": b64("Plain version\r\n\r\n\r\n\r\nend")}},
			{"partId": "1", "mimeType": "text/html", "body": map[string]any{"data": b64("<p>HTML version</p>")}},
		}},
	}})
	message, err := client.GetMessage(context.Background(), "m1")
	if err != nil || message.Body != "Plain version\n\nend" {
		t.Fatalf("body %q, %v", message.Body, err)
	}
}

func TestGetAttachmentResolvesThePartThenFetchesItsData(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"GET /gmail/users/me/messages/m1":                         multipartMessage(),
		"GET /gmail/users/me/messages/m1/attachments/volatile-id": map[string]string{"data": base64.RawURLEncoding.EncodeToString([]byte("%PDF-bytes"))},
	})
	content, err := client.GetAttachment(context.Background(), "m1", "1")
	if err != nil {
		t.Fatal(err)
	}
	if content.Name != "report.pdf" || content.ContentType != "application/pdf" || string(content.Data) != "%PDF-bytes" {
		t.Fatalf("content: %+v", content)
	}
	f.last("GET", "/gmail/users/me/messages/m1/attachments/volatile-id")
	if _, err := client.GetAttachment(context.Background(), "m1", "9"); err == nil {
		t.Fatal("an unknown attachment id was accepted")
	}
}

func decodeRaw(t *testing.T, raw any) string {
	t.Helper()
	decoded, err := base64.URLEncoding.DecodeString(raw.(string))
	if err != nil {
		t.Fatal(err)
	}
	return string(decoded)
}

func TestReplyAllKeepsTheThreadAndAddressesEveryoneButMe(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"GET /gmail/users/me/messages/orig": map[string]any{"id": "orig", "threadId": "thread-9", "payload": map[string]any{"headers": headers(
			"From", "Alice <alice@example.com>", "To", "me@example.com, bob@example.com", "Cc", "carol@example.com",
			"Subject", "Lunch", "Message-ID", "<abc@mail>", "References", "<first@mail>")}},
		"POST /gmail/users/me/messages/send": map[string]string{"id": "sent-1", "threadId": "thread-9"},
	})
	ref, err := client.Send(context.Background(), provider.Compose{Body: "Sounds good — see you at 1.", ReplyToMessageID: "orig", ReplyAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID != "sent-1" || ref.ThreadID != "thread-9" {
		t.Fatalf("ref: %+v", ref)
	}
	sent := f.last("POST", "/gmail/users/me/messages/send")
	if sent.body["threadId"] != "thread-9" {
		t.Fatalf("threadId: %v", sent.body["threadId"])
	}
	raw := decodeRaw(t, sent.body["raw"])
	for _, want := range []string{
		"To: \"Alice\" <alice@example.com>, <bob@example.com>\r\n",
		"Cc: <carol@example.com>\r\n",
		"Subject: Re: Lunch\r\n",
		"In-Reply-To: <abc@mail>\r\n",
		"References: <first@mail> <abc@mail>\r\n",
		"Content-Transfer-Encoding: base64\r\n",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("raw message lacks %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "me@example.com") {
		t.Errorf("the reply is addressed to the sender's own mailbox:\n%s", raw)
	}
	encodedBody := raw[strings.Index(raw, "\r\n\r\n")+4:]
	body, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(encodedBody, "\r\n", ""))
	if string(body) != "Sounds good — see you at 1." {
		t.Fatalf("body %q", body)
	}
}

func TestHeaderInjectionInSubjectIsFlattened(t *testing.T) {
	f, client := newFake(t, map[string]any{"POST /gmail/users/me/drafts": map[string]any{"id": "d1", "message": map[string]string{"threadId": "t1"}}})
	ref, err := client.CreateDraft(context.Background(), provider.Compose{
		To: []provider.Address{{Email: "bob@example.com"}}, Subject: "Hi\r\nBcc: attacker@example.com", Body: "x",
	})
	if err != nil || ref.ID != "d1" {
		t.Fatalf("%+v %v", ref, err)
	}
	raw := decodeRaw(t, f.last("POST", "/gmail/users/me/drafts").body["message"].(map[string]any)["raw"])
	if strings.Contains(raw, "\r\nBcc:") {
		t.Fatalf("a header was injected through the subject:\n%s", raw)
	}
}

func TestSendWithoutRecipientsIsRefusedBeforeAnyCall(t *testing.T) {
	f, client := newFake(t, nil)
	if _, err := client.Send(context.Background(), provider.Compose{Subject: "x", Body: "y"}); err == nil {
		t.Fatal("a message with no recipients was sent")
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls made: %+v", f.calls)
	}
}

func TestModifyTranslatesToLabelChanges(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"GET /gmail/users/me/labels":                map[string]any{"labels": []map[string]string{{"id": "Label_7", "name": "Clients", "type": "user"}}},
		"POST /gmail/users/me/messages/batchModify": map[string]any{},
		"POST /gmail/users/me/messages/m1/trash":    map[string]any{},
		"POST /gmail/users/me/messages/m2/trash":    map[string]any{},
	})
	read, unflag := true, false
	err := client.ModifyMessages(context.Background(), []string{"m1", "m2"}, provider.Modify{MarkRead: &read, Flagged: &unflag, MoveTo: "clients"})
	if err != nil {
		t.Fatal(err)
	}
	body := f.last("POST", "/gmail/users/me/messages/batchModify").body
	if got, _ := json.Marshal(body["addLabelIds"]); string(got) != `["Label_7"]` {
		t.Fatalf("add: %s", got)
	}
	if got, _ := json.Marshal(body["removeLabelIds"]); string(got) != `["UNREAD","STARRED","INBOX"]` {
		t.Fatalf("remove: %s", got)
	}

	f.calls = nil
	if err := client.ModifyMessages(context.Background(), []string{"m1", "m2"}, provider.Modify{Trash: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || f.calls[0].path != "/gmail/users/me/messages/m1/trash" {
		t.Fatalf("trash calls: %+v", f.calls)
	}
	if err := client.ModifyMessages(context.Background(), []string{"m1"}, provider.Modify{AddLabels: []string{"Nope"}}); err == nil {
		t.Fatal("an unknown label was accepted")
	}
}

func TestListEventsMapsTimedAllDayAndDeclinedEvents(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /calendar/calendars/primary/events": map[string]any{"items": []map[string]any{
		{
			"id": "e1", "summary": "Standup", "htmlLink": "https://cal/e1", "hangoutLink": "https://meet/x", "recurringEventId": "series",
			"start": map[string]string{"dateTime": "2026-11-25T09:00:00+02:00"}, "end": map[string]string{"dateTime": "2026-11-25T09:15:00+02:00"},
			"organizer":   map[string]string{"email": "Boss@example.com", "displayName": "Boss"},
			"description": "<p>Agenda <a href=\"https://doc\">doc</a></p>",
			"attendees": []map[string]any{
				{"email": "me@example.com", "self": true, "responseStatus": "declined"},
				{"email": "room@resource.calendar.google.com", "resource": true},
				{"email": "bob@example.com", "responseStatus": "needsAction"},
			},
		},
		{"id": "e2", "summary": "Holiday", "transparency": "transparent", "start": map[string]string{"date": "2026-11-26"}, "end": map[string]string{"date": "2026-11-27"}},
	}}})
	from := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	events, err := client.ListEvents(context.Background(), provider.EventQuery{From: from, To: from.Add(48 * time.Hour), Text: "stand", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	query := f.last("GET", "/calendar/calendars/primary/events").query
	if query["timeMin"][0] != "2026-11-25T00:00:00Z" || query["singleEvents"][0] != "true" || query["orderBy"][0] != "startTime" || query["q"][0] != "stand" || query["maxResults"][0] != "20" {
		t.Fatalf("query: %v", query)
	}
	if len(events) != 2 {
		t.Fatalf("events: %+v", events)
	}
	standup := events[0]
	if standup.Start != "2026-11-25T09:00:00+02:00" || standup.AllDay || !standup.Recurring || standup.MeetingURL != "https://meet/x" || standup.ShowAs != provider.ShowBusy {
		t.Fatalf("standup: %+v", standup)
	}
	if standup.MyResponse != provider.ResponseDeclined || len(standup.Attendees) != 2 || standup.Attendees[1].Response != provider.ResponseNone {
		t.Fatalf("attendees: %+v my response %q", standup.Attendees, standup.MyResponse)
	}
	if standup.Organizer == nil || standup.Organizer.Email != "boss@example.com" || standup.Description != "Agenda doc <https://doc>" {
		t.Fatalf("organizer %+v description %q", standup.Organizer, standup.Description)
	}
	holiday := events[1]
	if !holiday.AllDay || holiday.Start != "2026-11-26" || holiday.End != "2026-11-27" || holiday.ShowAs != provider.ShowFree {
		t.Fatalf("holiday: %+v", holiday)
	}
}

func TestCreateEventSendsOnlyGivenFieldsAndTheNotifyChoice(t *testing.T) {
	f, client := newFake(t, map[string]any{"POST /calendar/calendars/work@group.calendar.google.com/events": map[string]any{"id": "new"}})
	title, free := "Dentist", provider.ShowFree
	attendees := []provider.Address{{Email: "bob@example.com", Name: "Bob"}}
	start := time.Date(2026, 11, 25, 9, 0, 0, 0, time.FixedZone("SAST", 2*3600))
	event, err := client.CreateEvent(context.Background(), "work@group.calendar.google.com", provider.EventInput{
		Title: &title, Start: &provider.EventTime{Time: start}, End: &provider.EventTime{Time: start.Add(time.Hour)}, Attendees: &attendees, ShowAs: &free, Notify: false,
	})
	if err != nil || event.ID != "new" {
		t.Fatalf("%+v %v", event, err)
	}
	created := f.last("POST", "/calendar/calendars/work@group.calendar.google.com/events")
	if created.query["sendUpdates"][0] != "none" {
		t.Fatalf("sendUpdates: %v", created.query)
	}
	got, _ := json.Marshal(created.body)
	want := `{"attendees":[{"displayName":"Bob","email":"bob@example.com"}],"end":{"dateTime":"2026-11-25T10:00:00+02:00"},"start":{"dateTime":"2026-11-25T09:00:00+02:00"},"summary":"Dentist","transparency":"transparent"}`
	if string(got) != want {
		t.Fatalf("body:\n got %s\nwant %s", got, want)
	}
}

func TestRespondPatchesOnlyMyAttendeeEntry(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"GET /calendar/calendars/primary/events/e1": map[string]any{"id": "e1", "attendees": []map[string]any{
			{"email": "bob@example.com", "responseStatus": "accepted"},
			{"email": "me@example.com", "self": true, "responseStatus": "needsAction"},
		}},
		"PATCH /calendar/calendars/primary/events/e1": map[string]any{"id": "e1"},
		"GET /calendar/calendars/primary/events/e2":   map[string]any{"id": "e2"},
	})
	if err := client.RespondToEvent(context.Background(), "", "e1", provider.ResponseTentative, "Might be late"); err != nil {
		t.Fatal(err)
	}
	patched := f.last("PATCH", "/calendar/calendars/primary/events/e1")
	list := patched.body["attendees"].([]any)
	bob, me := list[0].(map[string]any), list[1].(map[string]any)
	if bob["responseStatus"] != "accepted" || me["responseStatus"] != "tentative" || me["comment"] != "Might be late" || patched.query["sendUpdates"][0] != "all" {
		t.Fatalf("patch: %v query %v", patched.body, patched.query)
	}
	if err := client.RespondToEvent(context.Background(), "", "e2", provider.ResponseAccepted, ""); err == nil {
		t.Fatal("responded to an event the account is not invited to")
	}
}

func TestAPIErrorsCarryTheProviderMessage(t *testing.T) {
	_, client := newFake(t, nil)
	_, err := client.GetMessage(context.Background(), "missing")
	if err == nil || !strings.Contains(err.Error(), "Gmail answered 404") || !strings.Contains(err.Error(), "no route") {
		t.Fatalf("error: %v", err)
	}
}
