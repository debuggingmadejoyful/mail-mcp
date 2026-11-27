package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dovijoel/mail-mcp/internal/provider"
)

type fakeProvider struct {
	provider.Provider
	mu        sync.Mutex
	messages  []provider.MessageSummary
	nextPage  string
	events    []provider.Event
	calendars []provider.Calendar
	failWith  error
	queries   []provider.MessageQuery
	eventQs   []provider.EventQuery
	sent      []provider.Compose
	sentDraft []string
	drafts    []provider.Compose
	modified  []provider.Modify
	modIDs    [][]string
	created   []provider.EventInput
	updated   []provider.EventInput
	deleted   []string
	responses []string
	attached  provider.AttachmentContent
	thread    []provider.Message
}

func (f *fakeProvider) SearchMessages(_ context.Context, q provider.MessageQuery) (provider.MessagePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
	if f.failWith != nil {
		return provider.MessagePage{}, f.failWith
	}
	return provider.MessagePage{Messages: f.messages, NextPageToken: f.nextPage}, nil
}

func (f *fakeProvider) GetMessage(_ context.Context, id string) (provider.Message, error) {
	return provider.Message{MessageSummary: provider.MessageSummary{ID: id, Subject: "Subject of " + id}, Body: "body"}, f.failWith
}

func (f *fakeProvider) GetThread(context.Context, string) ([]provider.Message, error) {
	return f.thread, f.failWith
}

func (f *fakeProvider) GetAttachment(context.Context, string, string) (provider.AttachmentContent, error) {
	return f.attached, f.failWith
}

func (f *fakeProvider) ListCalendars(context.Context) ([]provider.Calendar, error) {
	return f.calendars, f.failWith
}

func (f *fakeProvider) ListEvents(_ context.Context, q provider.EventQuery) ([]provider.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.eventQs = append(f.eventQs, q)
	return f.events, f.failWith
}

func (f *fakeProvider) CreateDraft(_ context.Context, c provider.Compose) (provider.MessageRef, error) {
	f.drafts = append(f.drafts, c)
	return provider.MessageRef{ID: "draft-1"}, nil
}

func (f *fakeProvider) SendDraft(_ context.Context, id string) (provider.MessageRef, error) {
	f.sentDraft = append(f.sentDraft, id)
	return provider.MessageRef{ID: id}, nil
}

func (f *fakeProvider) Send(_ context.Context, c provider.Compose) (provider.MessageRef, error) {
	f.sent = append(f.sent, c)
	return provider.MessageRef{ID: "sent-1", ThreadID: "t-1"}, nil
}

func (f *fakeProvider) ModifyMessages(_ context.Context, ids []string, m provider.Modify) error {
	f.modIDs = append(f.modIDs, ids)
	f.modified = append(f.modified, m)
	return nil
}

func (f *fakeProvider) CreateEvent(_ context.Context, calendarID string, in provider.EventInput) (provider.Event, error) {
	f.created = append(f.created, in)
	return provider.Event{ID: "event-new", CalendarID: calendarID, Title: *in.Title}, nil
}

func (f *fakeProvider) UpdateEvent(_ context.Context, _, eventID string, in provider.EventInput) (provider.Event, error) {
	f.updated = append(f.updated, in)
	return provider.Event{ID: eventID}, nil
}

func (f *fakeProvider) DeleteEvent(_ context.Context, _, eventID string, notify bool) error {
	f.deleted = append(f.deleted, eventID)
	return nil
}

func (f *fakeProvider) RespondToEvent(_ context.Context, _, eventID, answer, _ string) error {
	f.responses = append(f.responses, eventID+":"+answer)
	return nil
}

type fakeDirectory struct {
	accounts  []Account
	providers map[string]*fakeProvider
}

func (d *fakeDirectory) Accounts(context.Context) ([]Account, error) { return d.accounts, nil }

func (d *fakeDirectory) Provider(_ context.Context, label string) (provider.Provider, error) {
	p, ok := d.providers[label]
	if !ok {
		return nil, errors.New("no provider for " + label)
	}
	return p, nil
}

type fakeFiles struct{ saved map[string][]byte }

func (f *fakeFiles) Save(name string, data []byte) (string, error) {
	if f.saved == nil {
		f.saved = map[string][]byte{}
	}
	f.saved[name] = data
	return "https://mcp.example.com/mail/files/abc/" + name, nil
}

type harness struct {
	t         *testing.T
	session   *mcp.ClientSession
	directory *fakeDirectory
	files     *fakeFiles
}

func newHarness(t *testing.T, allowWrites bool, labels ...string) *harness {
	t.Helper()
	h := &harness{t: t, directory: &fakeDirectory{providers: map[string]*fakeProvider{}}, files: &fakeFiles{}}
	for i, label := range labels {
		kind := "google"
		if i%2 == 1 {
			kind = "microsoft"
		}
		h.directory.accounts = append(h.directory.accounts, Account{Label: label, Provider: kind, Email: label + "@example.com"})
		h.directory.providers[label] = &fakeProvider{}
	}
	srv := New(h.directory, Options{AllowWrites: allowWrites, AccountsURL: "https://mcp.example.com/mail/accounts", Files: h.files})
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	h.session = session
	return h
}

func (h *harness) call(name string, args map[string]any) (map[string]any, string, bool) {
	h.t.Helper()
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	var structured map[string]any
	if !res.IsError {
		raw, _ := json.Marshal(res.StructuredContent)
		if len(raw) == 0 || raw[0] != '{' {
			h.t.Fatalf("%s: structured content is not an object: %s", name, raw)
		}
		json.Unmarshal(raw, &structured)
	}
	return structured, text.String(), res.IsError
}

func (h *harness) mustFail(name string, args map[string]any, wantInError string) {
	h.t.Helper()
	_, text, isErr := h.call(name, args)
	if !isErr || !strings.Contains(text, wantInError) {
		h.t.Fatalf("%s(%v): expected an error holding %q, got (error %v): %s", name, args, wantInError, isErr, text)
	}
}

func (h *harness) tools() map[string]*mcp.Tool {
	h.t.Helper()
	out := map[string]*mcp.Tool{}
	for tool, err := range h.session.Tools(context.Background(), nil) {
		if err != nil {
			h.t.Fatal(err)
		}
		out[tool.Name] = tool
	}
	return out
}

func names(tools map[string]*mcp.Tool) []string {
	out := make([]string, 0, len(tools))
	for name := range tools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func at(day, hour int) time.Time { return time.Date(2026, 11, day, hour, 0, 0, 0, time.UTC) }

func TestReadOnlyModeExposesOnlyReadTools(t *testing.T) {
	h := newHarness(t, false, "personal")
	tools := h.tools()
	if got, want := strings.Join(names(tools), ","), strings.Join(ReadOnlyToolNames(), ","); got != want {
		t.Fatalf("tools:\n got %s\nwant %s", got, want)
	}
	for name, tool := range tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s is not annotated read-only", name)
		}
	}
	for _, name := range WriteToolNames() {
		res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{"account": "personal"}})
		if err == nil && !res.IsError {
			t.Errorf("%s was callable in read-only mode", name)
		}
	}
}

func TestWriteModeAddsTheWriteToolsWithTheirSchemas(t *testing.T) {
	h := newHarness(t, true, "personal")
	tools := h.tools()
	want := append(ReadOnlyToolNames(), WriteToolNames()...)
	sort.Strings(want)
	if got := strings.Join(names(tools), ","); got != strings.Join(want, ",") {
		t.Fatalf("tools:\n got %s\nwant %s", got, strings.Join(want, ","))
	}
	properties := func(name string) map[string]any {
		raw, _ := json.Marshal(tools[name].InputSchema)
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		json.Unmarshal(raw, &schema)
		schema.Properties["__required"] = strings.Join(schema.Required, ",")
		return schema.Properties
	}
	send := properties("send_mail")
	for _, field := range []string{"account", "to", "subject", "body", "draft_id", "reply_to_message_id"} {
		if _, ok := send[field]; !ok {
			t.Errorf("send_mail schema lacks %s: %v", field, send)
		}
	}
	if !strings.Contains(send["__required"].(string), "account") {
		t.Errorf("send_mail does not require account: %v", send["__required"])
	}
	create := properties("create_event")
	for _, field := range []string{"account", "calendar_id", "title", "start", "end", "attendees", "notify_attendees"} {
		if _, ok := create[field]; !ok {
			t.Errorf("create_event schema lacks %s: %v", field, create)
		}
	}
	for _, name := range WriteToolNames() {
		if tools[name].Annotations.ReadOnlyHint {
			t.Errorf("%s is annotated read-only", name)
		}
	}
}

func TestSearchMergesAccountsNewestFirstAndKeepsWorkingWhenOneFails(t *testing.T) {
	h := newHarness(t, false, "personal", "work", "old")
	h.directory.providers["personal"].messages = []provider.MessageSummary{{ID: "p1", Subject: "Older", Date: at(20, 8)}, {ID: "p2", Subject: "Newest", Date: at(24, 8)}}
	h.directory.providers["personal"].nextPage = "personal-next"
	h.directory.providers["work"].messages = []provider.MessageSummary{{ID: "w1", Subject: "Middle", Date: at(22, 8)}}
	h.directory.providers["old"].failWith = errors.New(`the account "old" has lost its access and must be reconnected by the user at https://mcp.example.com/mail/accounts`)

	out, text, isErr := h.call("search_mail", map[string]any{"query": "invoice", "after": "2026-11-01", "unread_only": true, "folder": " Inbox "})
	if isErr {
		t.Fatalf("search failed: %s", text)
	}
	var order []string
	for _, m := range out["messages"].([]any) {
		entry := m.(map[string]any)
		order = append(order, entry["account"].(string)+"/"+entry["id"].(string))
	}
	if strings.Join(order, " ") != "personal/p2 work/w1 personal/p1" {
		t.Fatalf("order: %v", order)
	}
	errs := out["errors"].([]any)
	if len(errs) != 1 || errs[0].(map[string]any)["account"] != "old" || !strings.Contains(errs[0].(map[string]any)["error"].(string), "reconnected") {
		t.Fatalf("errors: %v", errs)
	}
	if tokens := out["next_page_tokens"].(map[string]any); len(tokens) != 1 || tokens["personal"] != "personal-next" {
		t.Fatalf("next page tokens: %v", out["next_page_tokens"])
	}
	q := h.directory.providers["work"].queries[0]
	if q.Text != "invoice" || !q.After.Equal(at(1, 0)) || !q.UnreadOnly || q.Folder != "Inbox" || q.Limit != defaultMailLimit {
		t.Fatalf("query passed to the provider: %+v", q)
	}
}

func TestSearchNarrowsToNamedAccountsAndValidatesInput(t *testing.T) {
	h := newHarness(t, false, "personal", "work")
	if _, text, isErr := h.call("search_mail", map[string]any{"accounts": []string{"WORK"}}); isErr {
		t.Fatalf("search: %s", text)
	}
	if len(h.directory.providers["personal"].queries) != 0 || len(h.directory.providers["work"].queries) != 1 {
		t.Fatal("the search did not stay within the named account")
	}
	h.mustFail("search_mail", map[string]any{"accounts": []string{"nope"}}, "connected accounts: personal, work")
	h.mustFail("search_mail", map[string]any{"after": "last tuesday"}, "after must be")
	h.mustFail("search_mail", map[string]any{"limit": 500}, "limit must be 1 to 50")
	h.mustFail("search_mail", map[string]any{"page_token": "abc"}, "name exactly that account")
	h.mustFail("search_mail", map[string]any{"page_token": "abc", "accounts": []string{"personal", "work"}}, "name exactly that account")
	if _, text, isErr := h.call("search_mail", map[string]any{"page_token": "abc", "accounts": []string{"work"}}); isErr {
		t.Fatalf("paging one account: %s", text)
	}
	if got := h.directory.providers["work"].queries[1].PageToken; got != "abc" {
		t.Fatalf("page token passed on: %q", got)
	}
}

func TestSearchFailsOutrightOnlyWhenEveryAccountFails(t *testing.T) {
	h := newHarness(t, false, "personal", "work")
	h.directory.providers["personal"].failWith = errors.New("boom one")
	h.directory.providers["work"].failWith = errors.New("boom two")
	h.mustFail("search_mail", map[string]any{}, "every account failed: personal: boom one; work: boom two")
}

func TestSingleItemToolsNeedAnAccountOnceThereAreSeveral(t *testing.T) {
	one := newHarness(t, false, "personal")
	out, text, isErr := one.call("get_message", map[string]any{"message_id": "m1"})
	if isErr || out["account"] != "personal" || out["subject"] != "Subject of m1" {
		t.Fatalf("single account: (error %v) %s", isErr, text)
	}

	two := newHarness(t, false, "personal", "work")
	two.mustFail("get_message", map[string]any{"message_id": "m1"}, "several accounts are connected, so pass account; connected accounts: personal, work")
	if out, text, isErr := two.call("get_message", map[string]any{"message_id": "m1", "account": " Work "}); isErr || out["account"] != "work" {
		t.Fatalf("named account: (error %v) %s", isErr, text)
	}

	none := newHarness(t, false)
	none.mustFail("get_message", map[string]any{"message_id": "m1"}, "https://mcp.example.com/mail/accounts")
	none.mustFail("search_mail", map[string]any{}, "no mail account is connected")
	if out, _, isErr := none.call("list_accounts", map[string]any{}); isErr || len(out["accounts"].([]any)) != 0 || out["accounts_url"] != "https://mcp.example.com/mail/accounts" {
		t.Fatalf("list_accounts with none: %v", out)
	}
}

func TestSendingAlwaysNeedsANamedAccount(t *testing.T) {
	h := newHarness(t, true, "personal")
	message := map[string]any{"to": []string{"Bob <bob@example.com>"}, "subject": "Hi", "body": "Hello"}
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_mail", Arguments: message})
	if err == nil && !res.IsError {
		t.Fatal("mail was sent without naming an account")
	}
	h.mustFail("send_mail", map[string]any{"account": "", "to": []string{"bob@example.com"}, "subject": "Hi", "body": "Hello"}, "pass account")
	if len(h.directory.providers["personal"].sent) != 0 {
		t.Fatal("a message reached the provider without an account being named")
	}

	message["account"] = "personal"
	out, text, isErr := h.call("send_mail", message)
	if isErr || out["sent"] != true || out["message_id"] != "sent-1" {
		t.Fatalf("send: (error %v) %s", isErr, text)
	}
	sent := h.directory.providers["personal"].sent[0]
	if len(sent.To) != 1 || sent.To[0].Email != "bob@example.com" || sent.To[0].Name != "Bob" || sent.Subject != "Hi" || sent.Body != "Hello" {
		t.Fatalf("composed: %+v", sent)
	}
}

func TestSendValidatesBeforeReachingTheProvider(t *testing.T) {
	h := newHarness(t, true, "personal")
	base := func(extra map[string]any) map[string]any {
		args := map[string]any{"account": "personal", "to": []string{"bob@example.com"}, "subject": "Hi", "body": "Hello"}
		for k, v := range extra {
			if v == nil {
				delete(args, k)
			} else {
				args[k] = v
			}
		}
		return args
	}
	h.mustFail("send_mail", base(map[string]any{"to": []string{"not an address"}}), "not an email address")
	h.mustFail("send_mail", base(map[string]any{"to": nil}), "at least one recipient")
	h.mustFail("send_mail", base(map[string]any{"subject": nil}), "subject is required")
	h.mustFail("send_mail", base(map[string]any{"body": "  "}), "body is required")
	h.mustFail("send_mail", base(map[string]any{"draft_id": "d1"}), "either draft_id or a message")
	if p := h.directory.providers["personal"]; len(p.sent)+len(p.sentDraft) != 0 {
		t.Fatal("an invalid message reached the provider")
	}

	if _, text, isErr := h.call("send_mail", map[string]any{"account": "personal", "draft_id": "d1"}); isErr {
		t.Fatalf("send draft: %s", text)
	}
	if _, text, isErr := h.call("send_mail", map[string]any{"account": "personal", "reply_to_message_id": "m1", "body": "Thanks", "reply_all": true}); isErr {
		t.Fatalf("reply without recipients or subject: %s", text)
	}
	p := h.directory.providers["personal"]
	if len(p.sentDraft) != 1 || p.sentDraft[0] != "d1" || len(p.sent) != 1 || !p.sent[0].ReplyAll || p.sent[0].ReplyToMessageID != "m1" {
		t.Fatalf("provider saw drafts %v sends %+v", p.sentDraft, p.sent)
	}
}

func TestModifyMailNeedsOneClearChange(t *testing.T) {
	h := newHarness(t, true, "personal", "work")
	h.mustFail("modify_mail", map[string]any{"account": "work", "message_ids": []string{"m1"}}, "say what to change")
	h.mustFail("modify_mail", map[string]any{"account": "work", "message_ids": []string{"m1"}, "archive": true, "trash": true}, "choose one of")
	h.mustFail("modify_mail", map[string]any{"account": "work", "message_ids": []string{" "}, "archive": true}, "message_ids must hold")
	h.mustFail("modify_mail", map[string]any{"account": "", "message_ids": []string{"m1"}, "archive": true}, "pass account")

	out, text, isErr := h.call("modify_mail", map[string]any{"account": "work", "message_ids": []string{"m1", "m2"}, "mark_read": false, "move_to": "Clients"})
	if isErr || out["modified"] != float64(2) {
		t.Fatalf("modify: (error %v) %s", isErr, text)
	}
	p := h.directory.providers["work"]
	if len(p.modified) != 1 || p.modified[0].MarkRead == nil || *p.modified[0].MarkRead || p.modified[0].MoveTo != "Clients" || len(p.modIDs[0]) != 2 {
		t.Fatalf("provider saw %+v for %v", p.modified, p.modIDs)
	}
	if len(h.directory.providers["personal"].modified) != 0 {
		t.Fatal("the other account was modified")
	}
}

func TestAttachmentTextIsInlinedAndEveryAttachmentGetsADownloadURL(t *testing.T) {
	h := newHarness(t, false, "personal")
	p := h.directory.providers["personal"]

	p.attached = provider.AttachmentContent{Name: "notes.txt", ContentType: "text/plain; charset=utf-8", Data: []byte("line one")}
	out, _, isErr := h.call("get_attachment", map[string]any{"message_id": "m1", "attachment_id": "a1"})
	if isErr || out["text"] != "line one" || out["url"] != "https://mcp.example.com/mail/files/abc/notes.txt" || out["size"] != float64(8) {
		t.Fatalf("text attachment: %v", out)
	}

	p.attached = provider.AttachmentContent{Name: "scan.pdf", ContentType: "application/pdf", Data: []byte{0x25, 0x50, 0x44, 0x46, 0xff, 0xfe}}
	out, _, isErr = h.call("get_attachment", map[string]any{"message_id": "m1", "attachment_id": "a2"})
	if _, hasText := out["text"]; isErr || hasText || out["url"] == "" {
		t.Fatalf("binary attachment: %v", out)
	}
	if string(h.files.saved["scan.pdf"]) != string(p.attached.Data) {
		t.Fatal("the stored file differs from the attachment")
	}

	p.attached = provider.AttachmentContent{Name: "page.html", ContentType: "text/html", Data: []byte("<p>Hi <b>you</b></p><script>bad()</script>")}
	if out, _, _ = h.call("get_attachment", map[string]any{"message_id": "m1", "attachment_id": "a3"}); out["text"] != "Hi you" {
		t.Fatalf("html attachment text: %v", out["text"])
	}
}

func TestEventsAreMergedInStartOrderAcrossAccounts(t *testing.T) {
	h := newHarness(t, false, "personal", "work")
	h.directory.providers["personal"].events = []provider.Event{
		{ID: "p-allday", Title: "Birthday", Start: "2026-11-26", End: "2026-11-27", AllDay: true},
		{ID: "p-late", Title: "Dinner", Start: "2026-11-25T19:00:00+02:00", End: "2026-11-25T21:00:00+02:00"},
	}
	h.directory.providers["work"].events = []provider.Event{{ID: "w-early", Title: "Standup", Start: "2026-11-25T07:00:00Z", End: "2026-11-25T07:15:00Z"}}
	out, text, isErr := h.call("list_events", map[string]any{"from": "2026-11-25", "to": "2026-11-28"})
	if isErr {
		t.Fatalf("list_events: %s", text)
	}
	var order []string
	for _, e := range out["events"].([]any) {
		entry := e.(map[string]any)
		order = append(order, entry["account"].(string)+"/"+entry["id"].(string))
	}
	if strings.Join(order, " ") != "work/w-early personal/p-late personal/p-allday" {
		t.Fatalf("order: %v", order)
	}
	q := h.directory.providers["work"].eventQs[0]
	if !q.From.Equal(at(25, 0)) || !q.To.Equal(at(28, 0)) || q.Limit != defaultEventLimit || q.CalendarID != "" {
		t.Fatalf("event query: %+v", q)
	}
	h.mustFail("list_events", map[string]any{"calendar_id": "cal-1"}, "name exactly that account")
	h.mustFail("list_events", map[string]any{"from": "2026-11-25", "to": "2026-11-24"}, "to must be later than from")
	h.mustFail("list_events", map[string]any{"from": "2026-01-01", "to": "2028-01-01"}, "longer than a year")
	if _, text, isErr := h.call("list_events", map[string]any{"calendar_id": "cal-1", "accounts": []string{"work"}}); isErr {
		t.Fatalf("one account's calendar: %s", text)
	}
}

func TestBusyTimesMergeOverlapsAndSkipFreeDeclinedAndCancelled(t *testing.T) {
	h := newHarness(t, false, "personal", "work")
	h.directory.providers["personal"].events = []provider.Event{
		{Title: "Gym", Start: "2026-11-25T08:00:00Z", End: "2026-11-25T09:30:00Z"},
		{Title: "Lunch hold", Start: "2026-11-25T12:00:00Z", End: "2026-11-25T13:00:00Z", ShowAs: provider.ShowFree},
		{Title: "Leave", Start: "2026-11-26", End: "2026-11-27", AllDay: true},
		{Title: "Before window", Start: "2026-11-24T23:00:00Z", End: "2026-11-25T01:00:00Z"},
	}
	h.directory.providers["work"].events = []provider.Event{
		{Title: "Standup", Start: "2026-11-25T11:00:00+02:00", End: "2026-11-25T12:00:00+02:00"},
		{Title: "Declined", Start: "2026-11-25T15:00:00Z", End: "2026-11-25T16:00:00Z", MyResponse: provider.ResponseDeclined},
		{Title: "Cancelled", Start: "2026-11-25T17:00:00Z", End: "2026-11-25T18:00:00Z", Cancelled: true},
		{Title: "Review", Start: "2026-11-25T14:00:00Z", End: "2026-11-25T14:30:00Z"},
	}
	out, text, isErr := h.call("find_busy_times", map[string]any{"from": "2026-11-25", "to": "2026-11-27"})
	if isErr {
		t.Fatalf("find_busy_times: %s", text)
	}
	raw, _ := json.Marshal(out["busy"])
	want := `[{"accounts":["personal"],"end":"2026-11-25T01:00:00Z","start":"2026-11-25T00:00:00Z"},{"accounts":["personal","work"],"end":"2026-11-25T10:00:00Z","start":"2026-11-25T08:00:00Z"},{"accounts":["work"],"end":"2026-11-25T14:30:00Z","start":"2026-11-25T14:00:00Z"}]`
	if string(raw) != want {
		t.Fatalf("busy:\n got %s\nwant %s", raw, want)
	}
	allDay := out["all_day"].([]any)
	if len(allDay) != 1 || allDay[0].(map[string]any)["title"] != "Leave" {
		t.Fatalf("all_day: %v", allDay)
	}
}

func TestCreateEventParsesTimesAndRefusesMixedOrBackwardRanges(t *testing.T) {
	h := newHarness(t, true, "personal")
	args := func(start, end string) map[string]any {
		return map[string]any{"account": "personal", "title": "Dentist", "start": start, "end": end}
	}
	h.mustFail("create_event", args("2026-11-25", "2026-11-25T10:00:00+02:00"), "both be dates or both be times")
	h.mustFail("create_event", args("2026-11-25T10:00:00+02:00", "2026-11-25T09:00:00+02:00"), "end must be later than start")
	h.mustFail("create_event", args("2026-11-25 10:00", "2026-11-25T11:00:00+02:00"), "start must be a time with an offset")
	h.mustFail("create_event", map[string]any{"account": "personal", "start": "2026-11-25", "end": "2026-11-26"}, "title, start and end are required")
	h.mustFail("create_event", map[string]any{"account": "personal", "title": "x", "start": "2026-11-25", "end": "2026-11-26", "show_as": "away"}, "show_as must be busy or free")
	h.mustFail("create_event", map[string]any{"account": "personal", "title": "x", "start": "2026-11-25", "end": "2026-11-26", "attendees": []string{"nobody"}}, "not an email address")
	if len(h.directory.providers["personal"].created) != 0 {
		t.Fatal("an invalid event reached the provider")
	}

	timed := args("2026-11-25T09:00:00+02:00", "2026-11-25T10:00:00+02:00")
	timed["attendees"] = []string{"Bob <bob@example.com>"}
	timed["notify_attendees"] = false
	out, text, isErr := h.call("create_event", timed)
	if isErr || out["id"] != "event-new" || out["account"] != "personal" {
		t.Fatalf("create: (error %v) %s", isErr, text)
	}
	if _, text, isErr := h.call("create_event", args("2026-11-26", "2026-11-26")); isErr {
		t.Fatalf("single all-day: %s", text)
	}
	created := h.directory.providers["personal"].created
	if created[0].Start.AllDay() || !created[0].Start.Time.Equal(at(25, 7)) || created[0].Notify || len(*created[0].Attendees) != 1 {
		t.Fatalf("timed input: %+v", created[0])
	}
	if !created[1].Start.AllDay() || created[1].End.Date != "2026-11-27" || !created[1].Notify {
		t.Fatalf("a one-day all-day event should end the next day and notify by default: start %+v end %+v notify %v", created[1].Start, created[1].End, created[1].Notify)
	}
}

func TestUpdateDeleteAndRespondRequireAccountAndValidInput(t *testing.T) {
	h := newHarness(t, true, "personal")
	h.mustFail("update_event", map[string]any{"account": "personal", "event_id": "e1"}, "say what to change")
	h.mustFail("update_event", map[string]any{"account": "personal", "event_id": "e1", "start": "2026-11-25"}, "start and end together")
	h.mustFail("update_event", map[string]any{"account": "", "event_id": "e1", "title": "New"}, "pass account")
	h.mustFail("delete_event", map[string]any{"account": "", "event_id": "e1"}, "pass account")
	h.mustFail("respond_to_event", map[string]any{"account": "personal", "event_id": "e1", "response": "maybe"}, "accepted, declined or tentative")

	if _, text, isErr := h.call("update_event", map[string]any{"account": "personal", "event_id": "e1", "attendees": []string{}}); isErr {
		t.Fatalf("clearing attendees: %s", text)
	}
	if _, text, isErr := h.call("delete_event", map[string]any{"account": "personal", "event_id": "e1"}); isErr {
		t.Fatalf("delete: %s", text)
	}
	if _, text, isErr := h.call("respond_to_event", map[string]any{"account": "personal", "event_id": "e2", "response": " Accepted "}); isErr {
		t.Fatalf("respond: %s", text)
	}
	p := h.directory.providers["personal"]
	if len(p.updated) != 1 || p.updated[0].Attendees == nil || len(*p.updated[0].Attendees) != 0 || p.updated[0].Title != nil {
		t.Fatalf("update input: %+v", p.updated)
	}
	if len(p.deleted) != 1 || p.deleted[0] != "e1" || len(p.responses) != 1 || p.responses[0] != "e2:accepted" {
		t.Fatalf("deleted %v responses %v", p.deleted, p.responses)
	}
}

func TestListCalendarsGroupsByAccountAndReportsFailures(t *testing.T) {
	h := newHarness(t, false, "personal", "work")
	h.directory.providers["personal"].calendars = []provider.Calendar{{ID: "primary", Name: "Dovi", Primary: true}}
	h.directory.providers["work"].failWith = errors.New("Outlook answered 503: ")
	out, text, isErr := h.call("list_calendars", map[string]any{})
	if isErr {
		t.Fatalf("list_calendars: %s", text)
	}
	accounts := out["accounts"].([]any)
	if len(accounts) != 1 || accounts[0].(map[string]any)["account"] != "personal" || len(out["errors"].([]any)) != 1 {
		t.Fatalf("result: %v", out)
	}
}

func TestLongThreadsAndListedDescriptionsAreCutToFitAResult(t *testing.T) {
	h := newHarness(t, false, "personal")
	p := h.directory.providers["personal"]
	for i := 0; i < 50; i++ {
		p.thread = append(p.thread, provider.Message{MessageSummary: provider.MessageSummary{ID: "m"}, Body: strings.Repeat("é", 30000)})
	}
	p.thread = append(p.thread, provider.Message{MessageSummary: provider.MessageSummary{ID: "short"}, Body: "ok"})
	out, text, isErr := h.call("get_thread", map[string]any{"thread_id": "t1"})
	if isErr {
		t.Fatalf("get_thread: %s", text)
	}
	messages := out["messages"].([]any)
	total := 0
	for _, m := range messages {
		total += len([]rune(m.(map[string]any)["body"].(string)))
	}
	first, last := messages[0].(map[string]any), messages[50].(map[string]any)
	if len(messages) != 51 || total > 51*minThreadBodyChars || first["body_truncated"] != true || last["body"] != "ok" || last["body_truncated"] != nil {
		t.Fatalf("%d messages, %d characters in total, first truncated %v, last %v", len(messages), total, first["body_truncated"], last["body"])
	}

	p.events = []provider.Event{{ID: "e1", Start: "2026-11-25T09:00:00Z", End: "2026-11-25T10:00:00Z", Description: strings.Repeat("x", 4000)}}
	listed, _, _ := h.call("list_events", map[string]any{"from": "2026-11-25", "to": "2026-11-26"})
	if got := len([]rune(listed["events"].([]any)[0].(map[string]any)["description"].(string))); got != listedDescription+1 {
		t.Fatalf("listed description is %d characters", got)
	}
}
