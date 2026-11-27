package microsoft

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dovijoel/mail-mcp/internal/provider"
)

type call struct {
	method string
	path   string
	query  map[string][]string
	body   map[string]any
	prefer string
}

type fakeGraph struct {
	t      *testing.T
	srv    *httptest.Server
	routes map[string]any
	status map[string]int
	calls  []call
}

func batchResponse() map[string]any {
	return map[string]any{"responses": []map[string]any{
		{"id": "all", "status": 200, "body": map[string]any{"value": []map[string]any{
			{"id": "id-inbox", "displayName": "Posvak in", "unreadItemCount": 3, "totalItemCount": 40},
			{"id": "id-archive", "displayName": "Argief", "totalItemCount": 900},
			{"id": "id-clients", "displayName": "Clients", "totalItemCount": 12},
		}}},
		{"id": "inbox", "status": 200, "body": map[string]any{"id": "id-inbox"}},
		{"id": "archive", "status": 200, "body": map[string]any{"id": "id-archive"}},
		{"id": "spam", "status": 404, "body": map[string]any{}},
	}}
}

func newFake(t *testing.T, routes map[string]any) (*fakeGraph, *Client) {
	f := &fakeGraph{t: t, routes: routes, status: map[string]int{}}
	if f.routes == nil {
		f.routes = map[string]any{}
	}
	if _, ok := f.routes["POST /v1.0/$batch"]; !ok {
		f.routes["POST /v1.0/$batch"] = batchResponse()
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		f.calls = append(f.calls, call{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: body, prefer: r.Header.Get("Prefer")})
		key := r.Method + " " + r.URL.Path
		response, ok := f.routes[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "ErrorItemNotFound", "message": "no route " + key}})
			return
		}
		if status := f.status[key]; status != 0 {
			w.WriteHeader(status)
		}
		if response != nil {
			json.NewEncoder(w).Encode(response)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f, NewWithBase(f.srv.Client(), "Me@Outlook.com", f.srv.URL+"/v1.0")
}

func (f *fakeGraph) last(method, path string) call {
	f.t.Helper()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method && f.calls[i].path == path {
			return f.calls[i]
		}
	}
	f.t.Fatalf("no %s %s among %d calls", method, path, len(f.calls))
	return call{}
}

func (f *fakeGraph) count(method, path string) int {
	n := 0
	for _, c := range f.calls {
		if c.method == method && c.path == path {
			n++
		}
	}
	return n
}

func person(name, email string) map[string]any {
	return map[string]any{"emailAddress": map[string]string{"name": name, "address": email}}
}

func TestSearchWithWordsUsesKQLAndNeverCombinesItWithAFilter(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/messages": map[string]any{"value": []map[string]any{}}})
	after := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	_, err := client.SearchMessages(context.Background(), provider.MessageQuery{
		Text: `invoice "final"`, From: "alice@example.com", Subject: "quarterly report", After: after, UnreadOnly: true, HasAttachment: true, Limit: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	q := f.last("GET", "/v1.0/me/messages").query
	want := `"from:alice@example.com subject:(quarterly report) received>=2026-11-01 hasattachment:true invoice final"`
	if q["$search"][0] != want {
		t.Fatalf("$search = %s\n    want %s", q["$search"][0], want)
	}
	if _, has := q["$filter"]; has {
		t.Fatal("$filter was sent together with $search, which Graph rejects")
	}
	if _, has := q["$orderby"]; has {
		t.Fatal("$orderby was sent together with $search, which Graph rejects")
	}
	if q["$top"][0] != "7" {
		t.Fatalf("$top: %v", q["$top"])
	}
}

func TestSearchWithoutWordsFiltersWithTheDateClauseFirst(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/mailFolders/inbox/messages": map[string]any{
		"value": []map[string]any{{
			"id": "AAA=", "conversationId": "conv-1", "subject": "Hello", "bodyPreview": "Hi  there\r\n", "isRead": false, "hasAttachments": true,
			"receivedDateTime": "2026-11-20T08:30:00Z", "webLink": "https://outlook.live.com/x", "parentFolderId": "id-inbox",
			"from": person("Alice", "ALICE@example.com"), "toRecipients": []any{person("", "me@outlook.com")},
			"flag": map[string]string{"flagStatus": "flagged"}, "categories": []string{"Red"},
		}},
		"@odata.nextLink": "PLACEHOLDER",
	}})
	before := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	page, err := client.SearchMessages(context.Background(), provider.MessageQuery{Folder: "Inbox", Before: before, UnreadOnly: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	listed := f.last("GET", "/v1.0/me/mailFolders/inbox/messages")
	if got := listed.query["$filter"][0]; got != "receivedDateTime ge 1900-01-01T00:00:00Z and receivedDateTime lt 2026-12-01T00:00:00Z and isRead eq false" {
		t.Fatalf("$filter: %s", got)
	}
	if listed.query["$orderby"][0] != "receivedDateTime desc" {
		t.Fatalf("$orderby: %v", listed.query["$orderby"])
	}
	if !strings.Contains(listed.prefer, `IdType="ImmutableId"`) || !strings.Contains(listed.prefer, `outlook.body-content-type="text"`) {
		t.Fatalf("Prefer header: %q", listed.prefer)
	}
	if len(page.Messages) != 1 {
		t.Fatalf("messages: %+v", page.Messages)
	}
	m := page.Messages[0]
	if m.ID != "AAA=" || m.ThreadID != "conv-1" || !m.Unread || !m.Flagged || !m.HasAttachments || m.From.Email != "alice@example.com" || m.Snippet != "Hi there" {
		t.Fatalf("message: %+v", m)
	}
	if strings.Join(m.Folders, ",") != "inbox,Red" {
		t.Fatalf("folders: %v", m.Folders)
	}
}

func TestSearchDropsResultsOutsideTheExactWindow(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/messages": map[string]any{"value": []map[string]any{
		{"id": "early", "receivedDateTime": "2026-11-01T05:00:00Z"},
		{"id": "inside", "receivedDateTime": "2026-11-01T12:00:00Z"},
		{"id": "inside-read", "receivedDateTime": "2026-11-01T13:00:00Z", "isRead": true},
	}}})
	page, err := client.SearchMessages(context.Background(), provider.MessageQuery{Text: "x", After: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), UnreadOnly: true, Limit: 10})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].ID != "inside" {
		t.Fatalf("%+v %v", page.Messages, err)
	}
	if search := f.last("GET", "/v1.0/me/messages").query["$search"][0]; strings.Contains(strings.ToLower(search), "isread") {
		t.Fatalf("isRead is not searchable in Graph, yet $search was %s", search)
	}
}

func TestPageTokenMustPointAtThisGraphBase(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/messages": map[string]any{"value": []map[string]any{{"id": "next-1", "receivedDateTime": "2026-11-01T12:00:00Z"}}}})
	if _, err := client.SearchMessages(context.Background(), provider.MessageQuery{PageToken: "https://attacker.example/v1.0/me/messages", Limit: 5}); err == nil {
		t.Fatal("a page token pointing at another host was followed")
	}
	if n := f.count("GET", "/v1.0/me/messages"); n != 0 {
		t.Fatalf("%d requests made for a foreign page token", n)
	}
	page, err := client.SearchMessages(context.Background(), provider.MessageQuery{PageToken: f.srv.URL + "/v1.0/me/messages?$skiptoken=abc", Limit: 5})
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("%+v %v", page, err)
	}
	if f.last("GET", "/v1.0/me/messages").query["$skiptoken"][0] != "abc" {
		t.Fatal("the next link was not followed as given")
	}
}

func TestCustomFolderResolvesByNameAndUnknownOnesFail(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/mailFolders/id-clients/messages": map[string]any{"value": []map[string]any{}}})
	if _, err := client.SearchMessages(context.Background(), provider.MessageQuery{Folder: "clients", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	f.last("GET", "/v1.0/me/mailFolders/id-clients/messages")
	if _, err := client.SearchMessages(context.Background(), provider.MessageQuery{Folder: "nope", Limit: 5}); err == nil {
		t.Fatal("an unknown folder was accepted")
	}
	if n := f.count("POST", "/v1.0/$batch"); n != 1 {
		t.Fatalf("folders were loaded %d times", n)
	}
	for _, inner := range f.last("POST", "/v1.0/$batch").body["requests"].([]any) {
		headers, _ := inner.(map[string]any)["headers"].(map[string]any)
		if prefer, _ := headers["Prefer"].(string); !strings.Contains(prefer, `IdType="ImmutableId"`) {
			t.Fatalf("a batched request lacks the Prefer header the other calls send: %v", inner)
		}
	}
}

func TestListFoldersUsesWellKnownNamesWhateverTheMailboxLanguage(t *testing.T) {
	_, client := newFake(t, nil)
	folders, err := client.ListFolders(context.Background())
	if err != nil || len(folders) != 3 {
		t.Fatalf("%+v %v", folders, err)
	}
	if folders[0].Name != "inbox" || !folders[0].System || folders[0].Unread != 3 || folders[1].Name != "archive" || folders[2].Name != "Clients" || folders[2].System {
		t.Fatalf("folders: %+v", folders)
	}
}

func TestGetMessageConvertsHTMLAndListsAttachments(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/messages/AAA=": map[string]any{
		"id": "AAA=", "subject": "Report", "receivedDateTime": "2026-11-20T08:30:00Z",
		"body":          map[string]string{"contentType": "html", "content": "<div>Hello<br>there</div>"},
		"bccRecipients": []any{person("", "hidden@example.com")},
		"attachments":   []map[string]any{{"id": "att-1", "name": "report.pdf", "contentType": "application/pdf", "size": 99, "isInline": false}},
	}})
	message, err := client.GetMessage(context.Background(), "AAA=")
	if err != nil {
		t.Fatal(err)
	}
	if message.Body != "Hello\nthere" || len(message.Attachments) != 1 || message.Attachments[0].ID != "att-1" || message.Bcc[0].Email != "hidden@example.com" {
		t.Fatalf("message: %+v", message)
	}
	if expand := f.last("GET", "/v1.0/me/messages/AAA=").query["$expand"][0]; !strings.HasPrefix(expand, "attachments(") {
		t.Fatalf("$expand: %s", expand)
	}
}

func TestThreadIsSortedOldestFirstAndQuotesAreEscaped(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/messages": map[string]any{"value": []map[string]any{
		{"id": "late", "receivedDateTime": "2026-11-20T10:00:00Z", "body": map[string]string{"contentType": "text", "content": "second"}},
		{"id": "early", "receivedDateTime": "2026-11-20T08:00:00Z", "body": map[string]string{"contentType": "text", "content": "first"}},
	}}})
	messages, err := client.GetThread(context.Background(), "conv'1")
	if err != nil || len(messages) != 2 || messages[0].ID != "early" {
		t.Fatalf("%+v %v", messages, err)
	}
	if got := f.last("GET", "/v1.0/me/messages").query["$filter"][0]; got != "conversationId eq 'conv''1'" {
		t.Fatalf("$filter: %s", got)
	}
}

func TestAttachmentMustBeAFile(t *testing.T) {
	_, client := newFake(t, map[string]any{
		"GET /v1.0/me/messages/m1/attachments/file": map[string]any{"@odata.type": "#microsoft.graph.fileAttachment", "name": "a.txt", "contentType": "text/plain", "contentBytes": base64.StdEncoding.EncodeToString([]byte("hello"))},
		"GET /v1.0/me/messages/m1/attachments/item": map[string]any{"@odata.type": "#microsoft.graph.itemAttachment", "name": "Forwarded"},
	})
	content, err := client.GetAttachment(context.Background(), "m1", "file")
	if err != nil || string(content.Data) != "hello" || content.Name != "a.txt" {
		t.Fatalf("%+v %v", content, err)
	}
	if _, err := client.GetAttachment(context.Background(), "m1", "item"); err == nil {
		t.Fatal("an item attachment was returned as a file")
	}
}

func TestNewMessageIsDraftedThenSent(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"POST /v1.0/me/messages":              map[string]any{"id": "draft-1", "conversationId": "conv-1"},
		"POST /v1.0/me/messages/draft-1/send": nil,
	})
	f.status["POST /v1.0/me/messages/draft-1/send"] = http.StatusAccepted
	ref, err := client.Send(context.Background(), provider.Compose{
		To: []provider.Address{{Name: "Bob", Email: "bob@example.com"}}, Cc: []provider.Address{{Email: "carol@example.com"}}, Subject: "Hi", Body: "Text body",
	})
	if err != nil || ref.ID != "draft-1" || ref.ThreadID != "conv-1" {
		t.Fatalf("%+v %v", ref, err)
	}
	got, _ := json.Marshal(f.last("POST", "/v1.0/me/messages").body)
	want := `{"bccRecipients":[],"body":{"content":"Text body","contentType":"Text"},"ccRecipients":[{"emailAddress":{"address":"carol@example.com"}}],"subject":"Hi","toRecipients":[{"emailAddress":{"address":"bob@example.com","name":"Bob"}}]}`
	if string(got) != want {
		t.Fatalf("draft body:\n got %s\nwant %s", got, want)
	}
	f.last("POST", "/v1.0/me/messages/draft-1/send")
}

func TestFailedSendReportsTheDraftThatWasLeftBehind(t *testing.T) {
	_, client := newFake(t, map[string]any{"POST /v1.0/me/messages": map[string]any{"id": "draft-1"}})
	_, err := client.Send(context.Background(), provider.Compose{To: []provider.Address{{Email: "bob@example.com"}}, Subject: "Hi", Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "saved as draft draft-1 but not sent") {
		t.Fatalf("error: %v", err)
	}
}

func TestReplyAllUsesCreateReplyAllAndPatchesOnlyOverrides(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"POST /v1.0/me/messages/orig/createReplyAll": map[string]any{"id": "draft-2", "conversationId": "conv-9"},
		"POST /v1.0/me/messages/orig/createReply":    map[string]any{"id": "draft-3", "conversationId": "conv-9"},
		"PATCH /v1.0/me/messages/draft-3":            map[string]any{},
	})
	ref, err := client.CreateDraft(context.Background(), provider.Compose{Body: "Agreed", ReplyToMessageID: "orig", ReplyAll: true})
	if err != nil || ref.ID != "draft-2" {
		t.Fatalf("%+v %v", ref, err)
	}
	if f.last("POST", "/v1.0/me/messages/orig/createReplyAll").body["comment"] != "Agreed" {
		t.Fatal("the reply text was not sent as the comment")
	}
	if n := f.count("PATCH", "/v1.0/me/messages/draft-2"); n != 0 {
		t.Fatal("the draft was patched although nothing was overridden")
	}

	if _, err := client.CreateDraft(context.Background(), provider.Compose{Body: "x", ReplyToMessageID: "orig", To: []provider.Address{{Email: "dan@example.com"}}}); err != nil {
		t.Fatal(err)
	}
	patch, _ := json.Marshal(f.last("PATCH", "/v1.0/me/messages/draft-3").body)
	if string(patch) != `{"toRecipients":[{"emailAddress":{"address":"dan@example.com"}}]}` {
		t.Fatalf("patch: %s", patch)
	}
}

func TestModifyPatchesThenMoves(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"GET /v1.0/me/messages/m1":       map[string]any{"id": "m1", "categories": []string{"Red", "Old"}},
		"PATCH /v1.0/me/messages/m1":     map[string]any{},
		"POST /v1.0/me/messages/m1/move": map[string]any{},
	})
	read := true
	err := client.ModifyMessages(context.Background(), []string{"m1"}, provider.Modify{MarkRead: &read, Archive: true, AddLabels: []string{"Blue", "red"}, RemoveLabels: []string{"old"}})
	if err != nil {
		t.Fatal(err)
	}
	patch, _ := json.Marshal(f.last("PATCH", "/v1.0/me/messages/m1").body)
	if string(patch) != `{"categories":["Red","Blue"],"isRead":true}` {
		t.Fatalf("patch: %s", patch)
	}
	if f.last("POST", "/v1.0/me/messages/m1/move").body["destinationId"] != "archive" {
		t.Fatal("archive did not move to the archive folder")
	}
	patchAt, moveAt := -1, -1
	for i, c := range f.calls {
		if c.method == "PATCH" {
			patchAt = i
		}
		if strings.HasSuffix(c.path, "/move") {
			moveAt = i
		}
	}
	if patchAt > moveAt {
		t.Fatal("the message was moved before it was patched")
	}

	f.calls = nil
	if err := client.ModifyMessages(context.Background(), []string{"m1"}, provider.Modify{MoveTo: "Clients"}); err != nil {
		t.Fatal(err)
	}
	if f.last("POST", "/v1.0/me/messages/m1/move").body["destinationId"] != "id-clients" {
		t.Fatal("a named folder was not resolved to its id")
	}
}

func TestCalendarViewMapsTimesResponsesAndFiltersByText(t *testing.T) {
	f, client := newFake(t, map[string]any{"GET /v1.0/me/calendarView": map[string]any{"value": []map[string]any{
		{
			"id": "e1", "subject": "Budget review", "bodyPreview": "Numbers", "type": "occurrence", "showAs": "busy", "webLink": "https://outlook/e1",
			"start": map[string]string{"dateTime": "2026-11-25T07:00:00.0000000", "timeZone": "UTC"}, "end": map[string]string{"dateTime": "2026-11-25T08:00:00.0000000", "timeZone": "UTC"},
			"location": map[string]string{"displayName": "Room 4"}, "organizer": person("Boss", "Boss@example.com"),
			"responseStatus": map[string]string{"response": "tentativelyAccepted"}, "onlineMeeting": map[string]string{"joinUrl": "https://teams/x"},
			"attendees": []map[string]any{
				{"type": "required", "emailAddress": map[string]string{"address": "bob@example.com"}, "status": map[string]string{"response": "declined"}},
				{"type": "resource", "emailAddress": map[string]string{"address": "room4@example.com"}},
			},
		},
		{"id": "e2", "subject": "Leave", "isAllDay": true, "showAs": "free", "type": "singleInstance",
			"start": map[string]string{"dateTime": "2026-11-26T00:00:00.0000000", "timeZone": "UTC"}, "end": map[string]string{"dateTime": "2026-11-27T00:00:00.0000000", "timeZone": "UTC"}},
	}}})
	from := time.Date(2026, 11, 25, 0, 0, 0, 0, time.FixedZone("SAST", 2*3600))
	events, err := client.ListEvents(context.Background(), provider.EventQuery{From: from, To: from.Add(72 * time.Hour), Limit: 10})
	if err != nil || len(events) != 2 {
		t.Fatalf("%+v %v", events, err)
	}
	view := f.last("GET", "/v1.0/me/calendarView")
	if view.query["startDateTime"][0] != "2026-11-24T22:00:00Z" || view.query["$orderby"][0] != "start/dateTime" || !strings.Contains(view.prefer, `outlook.timezone="UTC"`) {
		t.Fatalf("query %v prefer %q", view.query, view.prefer)
	}
	review := events[0]
	if review.Start != "2026-11-25T07:00:00Z" || review.End != "2026-11-25T08:00:00Z" || !review.Recurring || review.Location != "Room 4" || review.MeetingURL != "https://teams/x" {
		t.Fatalf("review: %+v", review)
	}
	if review.MyResponse != provider.ResponseTentative || len(review.Attendees) != 1 || review.Attendees[0].Response != provider.ResponseDeclined || review.Organizer.Email != "boss@example.com" {
		t.Fatalf("review people: %+v", review)
	}
	leave := events[1]
	if !leave.AllDay || leave.Start != "2026-11-26" || leave.End != "2026-11-27" || leave.ShowAs != provider.ShowFree || leave.Recurring {
		t.Fatalf("leave: %+v", leave)
	}

	filtered, err := client.ListEvents(context.Background(), provider.EventQuery{From: from, To: from.Add(72 * time.Hour), Text: "BUDGET", Limit: 10})
	if err != nil || len(filtered) != 1 || filtered[0].ID != "e1" {
		t.Fatalf("filtered: %+v %v", filtered, err)
	}
	if f.last("GET", "/v1.0/me/calendarView").query["$top"][0] != "200" {
		t.Fatal("a text filter should widen the page it filters from")
	}
}

func TestCreateEventConvertsToUTCAndMarksAllDay(t *testing.T) {
	f, client := newFake(t, map[string]any{
		"POST /v1.0/me/events":                 map[string]any{"id": "new"},
		"POST /v1.0/me/calendars/cal-2/events": map[string]any{"id": "new-2"},
	})
	title, location := "Dentist", "Clinic"
	start := time.Date(2026, 11, 25, 9, 0, 0, 0, time.FixedZone("SAST", 2*3600))
	attendees := []provider.Address{{Email: "bob@example.com"}}
	if _, err := client.CreateEvent(context.Background(), "", provider.EventInput{
		Title: &title, Location: &location, Start: &provider.EventTime{Time: start}, End: &provider.EventTime{Time: start.Add(time.Hour)}, Attendees: &attendees,
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(f.last("POST", "/v1.0/me/events").body)
	want := `{"attendees":[{"emailAddress":{"address":"bob@example.com"},"type":"required"}],"end":{"dateTime":"2026-11-25T08:00:00","timeZone":"UTC"},"isAllDay":false,"location":{"displayName":"Clinic"},"start":{"dateTime":"2026-11-25T07:00:00","timeZone":"UTC"},"subject":"Dentist"}`
	if string(got) != want {
		t.Fatalf("body:\n got %s\nwant %s", got, want)
	}

	if _, err := client.CreateEvent(context.Background(), "cal-2", provider.EventInput{
		Title: &title, Start: &provider.EventTime{Date: "2026-11-26"}, End: &provider.EventTime{Date: "2026-11-27"},
	}); err != nil {
		t.Fatal(err)
	}
	allDay := f.last("POST", "/v1.0/me/calendars/cal-2/events").body
	if allDay["isAllDay"] != true || allDay["start"].(map[string]any)["dateTime"] != "2026-11-26T00:00:00" {
		t.Fatalf("all-day body: %v", allDay)
	}
}

func TestRespondCallsTheMatchingAction(t *testing.T) {
	f, client := newFake(t, map[string]any{"POST /v1.0/me/events/e1/tentativelyAccept": nil})
	f.status["POST /v1.0/me/events/e1/tentativelyAccept"] = http.StatusAccepted
	if err := client.RespondToEvent(context.Background(), "", "e1", provider.ResponseTentative, "Maybe"); err != nil {
		t.Fatal(err)
	}
	body := f.last("POST", "/v1.0/me/events/e1/tentativelyAccept").body
	if body["comment"] != "Maybe" || body["sendResponse"] != true {
		t.Fatalf("body: %v", body)
	}
	if err := client.RespondToEvent(context.Background(), "", "e1", "maybe", ""); err == nil {
		t.Fatal("an unknown response was accepted")
	}
}

func TestGraphErrorsCarryTheCodeAndMessage(t *testing.T) {
	_, client := newFake(t, nil)
	_, err := client.GetMessage(context.Background(), "missing")
	if err == nil || !strings.Contains(err.Error(), "Outlook answered 404: ErrorItemNotFound no route") {
		t.Fatalf("error: %v", err)
	}
}
