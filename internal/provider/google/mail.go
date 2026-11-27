package google

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dovijoel/mail-mcp/internal/mailtext"
	"github.com/dovijoel/mail-mcp/internal/provider"
)

const (
	GmailBase    = "https://gmail.googleapis.com/gmail/v1"
	CalendarBase = "https://www.googleapis.com/calendar/v3"
	fetchWorkers = 6
)

type Client struct {
	gmail    provider.REST
	calendar provider.REST
	email    string

	labelsOnce sync.Once
	labels     []label
	labelsErr  error
}

func New(httpClient *http.Client, email string) *Client {
	return NewWithBases(httpClient, email, GmailBase, CalendarBase)
}

func NewWithBases(httpClient *http.Client, email, gmailBase, calendarBase string) *Client {
	return &Client{
		gmail:    provider.REST{Client: httpClient, Base: gmailBase, Name: "Gmail"},
		calendar: provider.REST{Client: httpClient, Base: calendarBase, Name: "Google Calendar"},
		email:    strings.ToLower(email),
	}
}

type header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type part struct {
	PartID   string   `json:"partId"`
	MimeType string   `json:"mimeType"`
	Filename string   `json:"filename"`
	Headers  []header `json:"headers"`
	Body     struct {
		AttachmentID string `json:"attachmentId"`
		Size         int64  `json:"size"`
		Data         string `json:"data"`
	} `json:"body"`
	Parts []part `json:"parts"`
}

type message struct {
	ID           string   `json:"id"`
	ThreadID     string   `json:"threadId"`
	LabelIDs     []string `json:"labelIds"`
	Snippet      string   `json:"snippet"`
	InternalDate string   `json:"internalDate"`
	Payload      part     `json:"payload"`
}

type label struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	MessagesTotal  int    `json:"messagesTotal"`
	MessagesUnread int    `json:"messagesUnread"`
}

var systemFolders = map[string]string{
	"INBOX": provider.FolderInbox,
	"SENT":  provider.FolderSent,
	"DRAFT": provider.FolderDrafts,
	"TRASH": provider.FolderTrash,
	"SPAM":  provider.FolderSpam,
}

func (p part) header(name string) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func quoteTerm(value string) string {
	value = strings.TrimSpace(strings.NewReplacer(`"`, "", "(", "", ")", "").Replace(value))
	if strings.ContainsAny(value, " \t") {
		return `"` + value + `"`
	}
	return value
}

func BuildQuery(q provider.MessageQuery) string {
	var terms []string
	add := func(format string, value string) {
		if strings.TrimSpace(value) != "" {
			terms = append(terms, fmt.Sprintf(format, quoteTerm(value)))
		}
	}
	add("from:%s", q.From)
	add("to:%s", q.To)
	add("subject:%s", q.Subject)
	if !q.After.IsZero() {
		terms = append(terms, "after:"+strconv.FormatInt(q.After.Unix(), 10))
	}
	if !q.Before.IsZero() {
		terms = append(terms, "before:"+strconv.FormatInt(q.Before.Unix(), 10))
	}
	if q.UnreadOnly {
		terms = append(terms, "is:unread")
	}
	if q.HasAttachment {
		terms = append(terms, "has:attachment")
	}
	switch folder := strings.ToLower(strings.TrimSpace(q.Folder)); folder {
	case "":
	case provider.FolderInbox, provider.FolderSent, provider.FolderDrafts, provider.FolderTrash, provider.FolderSpam:
		terms = append(terms, "in:"+folder)
	case provider.FolderArchive:
		terms = append(terms, "-in:inbox", "-in:sent", "-in:drafts", "-in:chats")
	default:
		terms = append(terms, "label:"+quoteTerm(strings.Join(strings.Fields(folder), "-")))
	}
	if text := strings.TrimSpace(q.Text); text != "" {
		terms = append(terms, text)
	}
	return strings.Join(terms, " ")
}

func (c *Client) SearchMessages(ctx context.Context, q provider.MessageQuery) (provider.MessagePage, error) {
	params := url.Values{"maxResults": {strconv.Itoa(q.Limit)}}
	if query := BuildQuery(q); query != "" {
		params.Set("q", query)
	}
	if q.PageToken != "" {
		params.Set("pageToken", q.PageToken)
	}
	if folder := strings.ToLower(q.Folder); folder == provider.FolderTrash || folder == provider.FolderSpam {
		params.Set("includeSpamTrash", "true")
	}
	var listing struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := c.gmail.Do(ctx, http.MethodGet, "/users/me/messages", params, nil, &listing); err != nil {
		return provider.MessagePage{}, err
	}

	fetched := make([]message, len(listing.Messages))
	errs := make([]error, len(listing.Messages))
	metadata := url.Values{"format": {"metadata"}, "metadataHeaders": {"From", "To", "Cc", "Subject", "Date"}}
	var wg sync.WaitGroup
	slots := make(chan struct{}, fetchWorkers)
	for i, m := range listing.Messages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			errs[i] = c.gmail.Do(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(m.ID), metadata, nil, &fetched[i])
		}()
	}
	wg.Wait()

	page := provider.MessagePage{NextPageToken: listing.NextPageToken}
	for i, m := range fetched {
		if errs[i] != nil {
			return provider.MessagePage{}, errs[i]
		}
		page.Messages = append(page.Messages, c.summary(ctx, m))
	}
	return page, nil
}

func (c *Client) summary(ctx context.Context, m message) provider.MessageSummary {
	millis, _ := strconv.ParseInt(m.InternalDate, 10, 64)
	s := provider.MessageSummary{
		ID:       m.ID,
		ThreadID: m.ThreadID,
		Subject:  m.Payload.header("Subject"),
		From:     mailtext.ParseAddress(m.Payload.header("From")),
		To:       mailtext.ParseAddresses(m.Payload.header("To")),
		Cc:       mailtext.ParseAddresses(m.Payload.header("Cc")),
		Date:     time.UnixMilli(millis).UTC(),
		Snippet:  html.UnescapeString(m.Snippet),
		WebLink:  "https://mail.google.com/mail/?authuser=" + url.QueryEscape(c.email) + "#all/" + m.ThreadID,
	}
	for _, id := range m.LabelIDs {
		switch {
		case id == "UNREAD":
			s.Unread = true
		case id == "STARRED":
			s.Flagged = true
		case systemFolders[id] != "":
			s.Folders = append(s.Folders, systemFolders[id])
		case strings.HasPrefix(id, "Label_"):
			if name := c.labelName(ctx, id); name != "" {
				s.Folders = append(s.Folders, name)
			}
		}
	}
	return s
}

func (c *Client) loadLabels(ctx context.Context) ([]label, error) {
	c.labelsOnce.Do(func() {
		var listing struct {
			Labels []label `json:"labels"`
		}
		c.labelsErr = c.gmail.Do(ctx, http.MethodGet, "/users/me/labels", nil, nil, &listing)
		c.labels = listing.Labels
	})
	return c.labels, c.labelsErr
}

func (c *Client) labelName(ctx context.Context, id string) string {
	labels, _ := c.loadLabels(ctx)
	for _, l := range labels {
		if l.ID == id {
			return l.Name
		}
	}
	return ""
}

func (c *Client) labelID(ctx context.Context, name string) (string, error) {
	labels, err := c.loadLabels(ctx)
	if err != nil {
		return "", err
	}
	for _, l := range labels {
		if strings.EqualFold(l.Name, name) || l.ID == name {
			return l.ID, nil
		}
	}
	return "", fmt.Errorf("Gmail has no label %q", name)
}

func decodeBody(data string) string {
	raw, err := base64.URLEncoding.DecodeString(data)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
		if err != nil {
			return ""
		}
	}
	return strings.ToValidUTF8(string(raw), "")
}

type bodies struct {
	plain       strings.Builder
	html        strings.Builder
	attachments []provider.Attachment
}

func (b *bodies) walk(p part) {
	disposition := strings.ToLower(p.header("Content-Disposition"))
	isAttachment := p.Filename != "" || strings.HasPrefix(disposition, "attachment")
	switch {
	case isAttachment:
		b.attachments = append(b.attachments, provider.Attachment{
			ID:          p.PartID,
			Name:        p.Filename,
			ContentType: p.MimeType,
			Size:        p.Body.Size,
			Inline:      strings.HasPrefix(disposition, "inline") || p.header("Content-ID") != "",
		})
	case p.MimeType == "text/plain":
		b.plain.WriteString(decodeBody(p.Body.Data))
	case p.MimeType == "text/html":
		b.html.WriteString(decodeBody(p.Body.Data))
	}
	for _, child := range p.Parts {
		b.walk(child)
	}
}

func (c *Client) full(ctx context.Context, m message) provider.Message {
	var b bodies
	b.walk(m.Payload)
	text := mailtext.Tidy(b.plain.String())
	if text == "" {
		text = mailtext.FromHTML(b.html.String())
	}
	out := provider.Message{MessageSummary: c.summary(ctx, m), Attachments: b.attachments}
	out.Bcc = mailtext.ParseAddresses(m.Payload.header("Bcc"))
	out.Body, out.BodyTruncated = provider.Truncate(text)
	for _, a := range b.attachments {
		if !a.Inline {
			out.HasAttachments = true
		}
	}
	return out
}

func (c *Client) rawMessage(ctx context.Context, id, format string) (message, error) {
	var m message
	err := c.gmail.Do(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(id), url.Values{"format": {format}}, nil, &m)
	return m, err
}

func (c *Client) GetMessage(ctx context.Context, id string) (provider.Message, error) {
	m, err := c.rawMessage(ctx, id, "full")
	if err != nil {
		return provider.Message{}, err
	}
	return c.full(ctx, m), nil
}

func (c *Client) GetThread(ctx context.Context, threadID string) ([]provider.Message, error) {
	var thread struct {
		Messages []message `json:"messages"`
	}
	if err := c.gmail.Do(ctx, http.MethodGet, "/users/me/threads/"+url.PathEscape(threadID), url.Values{"format": {"full"}}, nil, &thread); err != nil {
		return nil, err
	}
	out := make([]provider.Message, 0, len(thread.Messages))
	for _, m := range thread.Messages {
		out = append(out, c.full(ctx, m))
	}
	return out, nil
}

func findPart(p part, partID string) (part, bool) {
	if p.PartID == partID && (p.Filename != "" || p.Body.AttachmentID != "") {
		return p, true
	}
	for _, child := range p.Parts {
		if found, ok := findPart(child, partID); ok {
			return found, true
		}
	}
	return part{}, false
}

func (c *Client) GetAttachment(ctx context.Context, messageID, attachmentID string) (provider.AttachmentContent, error) {
	m, err := c.rawMessage(ctx, messageID, "full")
	if err != nil {
		return provider.AttachmentContent{}, err
	}
	p, ok := findPart(m.Payload, attachmentID)
	if !ok {
		return provider.AttachmentContent{}, fmt.Errorf("message %s has no attachment %q", messageID, attachmentID)
	}
	data := p.Body.Data
	if data == "" {
		var fetched struct {
			Data string `json:"data"`
		}
		path := "/users/me/messages/" + url.PathEscape(messageID) + "/attachments/" + url.PathEscape(p.Body.AttachmentID)
		if err := c.gmail.Do(ctx, http.MethodGet, path, nil, nil, &fetched); err != nil {
			return provider.AttachmentContent{}, err
		}
		data = fetched.Data
	}
	raw, err := base64.URLEncoding.DecodeString(data)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
		if err != nil {
			return provider.AttachmentContent{}, fmt.Errorf("Gmail returned an attachment that could not be decoded: %w", err)
		}
	}
	return provider.AttachmentContent{Name: p.Filename, ContentType: p.MimeType, Data: raw}, nil
}

func (c *Client) ListFolders(ctx context.Context) ([]provider.Folder, error) {
	labels, err := c.loadLabels(ctx)
	if err != nil {
		return nil, err
	}
	var out []provider.Folder
	var counted []int
	for _, l := range labels {
		name, system := systemFolders[l.ID]
		switch {
		case system:
			counted = append(counted, len(out))
			out = append(out, provider.Folder{ID: l.ID, Name: name, System: true})
		case l.Type == "user":
			out = append(out, provider.Folder{ID: l.ID, Name: l.Name})
		}
	}
	errs := make([]error, len(counted))
	var wg sync.WaitGroup
	for n, index := range counted {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var detail label
			errs[n] = c.gmail.Do(ctx, http.MethodGet, "/users/me/labels/"+url.PathEscape(out[index].ID), nil, nil, &detail)
			out[index].Unread, out[index].Total = detail.MessagesUnread, detail.MessagesTotal
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

type outgoing struct {
	Raw      string `json:"raw"`
	ThreadID string `json:"threadId,omitempty"`
}

func (c *Client) withoutSelf(list []provider.Address) []provider.Address {
	var out []provider.Address
	for _, a := range list {
		if a.Email != c.email {
			out = append(out, a)
		}
	}
	return out
}

func (c *Client) build(ctx context.Context, compose provider.Compose) (outgoing, error) {
	headers := mailtext.Headers{To: compose.To, Cc: compose.Cc, Bcc: compose.Bcc, Subject: compose.Subject}
	threadID := ""
	if compose.ReplyToMessageID != "" {
		var original message
		params := url.Values{"format": {"metadata"}, "metadataHeaders": {"From", "To", "Cc", "Subject", "Reply-To", "Message-ID", "References"}}
		if err := c.gmail.Do(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(compose.ReplyToMessageID), params, nil, &original); err != nil {
			return outgoing{}, err
		}
		threadID = original.ThreadID
		messageID := original.Payload.header("Message-ID")
		headers.InReplyTo = messageID
		headers.References = strings.TrimSpace(original.Payload.header("References") + " " + messageID)
		if headers.Subject == "" {
			headers.Subject = mailtext.ReplySubject(original.Payload.header("Subject"))
		}
		if len(headers.To) == 0 {
			replyTo := original.Payload.header("Reply-To")
			if replyTo == "" {
				replyTo = original.Payload.header("From")
			}
			headers.To = mailtext.ParseAddresses(replyTo)
			if compose.ReplyAll {
				headers.To = append(headers.To, c.withoutSelf(mailtext.ParseAddresses(original.Payload.header("To")))...)
				if len(headers.Cc) == 0 {
					headers.Cc = c.withoutSelf(mailtext.ParseAddresses(original.Payload.header("Cc")))
				}
			}
		}
	}
	if len(headers.To)+len(headers.Cc)+len(headers.Bcc) == 0 {
		return outgoing{}, fmt.Errorf("the message has no recipients")
	}
	raw := mailtext.BuildRFC822(headers, compose.Body)
	return outgoing{Raw: base64.URLEncoding.EncodeToString(raw), ThreadID: threadID}, nil
}

func (c *Client) CreateDraft(ctx context.Context, compose provider.Compose) (provider.MessageRef, error) {
	built, err := c.build(ctx, compose)
	if err != nil {
		return provider.MessageRef{}, err
	}
	var draft struct {
		ID      string `json:"id"`
		Message struct {
			ThreadID string `json:"threadId"`
		} `json:"message"`
	}
	if err := c.gmail.Do(ctx, http.MethodPost, "/users/me/drafts", nil, map[string]any{"message": built}, &draft); err != nil {
		return provider.MessageRef{}, err
	}
	return provider.MessageRef{ID: draft.ID, ThreadID: draft.Message.ThreadID}, nil
}

func (c *Client) SendDraft(ctx context.Context, draftID string) (provider.MessageRef, error) {
	var sent message
	if err := c.gmail.Do(ctx, http.MethodPost, "/users/me/drafts/send", nil, map[string]string{"id": draftID}, &sent); err != nil {
		return provider.MessageRef{}, err
	}
	return provider.MessageRef{ID: sent.ID, ThreadID: sent.ThreadID}, nil
}

func (c *Client) Send(ctx context.Context, compose provider.Compose) (provider.MessageRef, error) {
	built, err := c.build(ctx, compose)
	if err != nil {
		return provider.MessageRef{}, err
	}
	var sent message
	if err := c.gmail.Do(ctx, http.MethodPost, "/users/me/messages/send", nil, built, &sent); err != nil {
		return provider.MessageRef{}, err
	}
	return provider.MessageRef{ID: sent.ID, ThreadID: sent.ThreadID}, nil
}

type labelChange struct {
	add    []string
	remove []string
	trash  bool
}

func (c *Client) plan(ctx context.Context, m provider.Modify) (labelChange, error) {
	change := labelChange{trash: m.Trash}
	toggle := func(set *bool, id string, invert bool) {
		if set == nil {
			return
		}
		if *set != invert {
			change.add = append(change.add, id)
		} else {
			change.remove = append(change.remove, id)
		}
	}
	toggle(m.MarkRead, "UNREAD", true)
	toggle(m.Flagged, "STARRED", false)
	if m.Archive {
		change.remove = append(change.remove, "INBOX")
	}
	switch target := strings.ToLower(strings.TrimSpace(m.MoveTo)); target {
	case "":
	case provider.FolderInbox:
		change.add = append(change.add, "INBOX")
	case provider.FolderArchive:
		change.remove = append(change.remove, "INBOX")
	case provider.FolderTrash:
		change.trash = true
	case provider.FolderSpam:
		change.add = append(change.add, "SPAM")
		change.remove = append(change.remove, "INBOX")
	case provider.FolderSent, provider.FolderDrafts:
		return labelChange{}, fmt.Errorf("Gmail cannot move a message to %s", target)
	default:
		id, err := c.labelID(ctx, m.MoveTo)
		if err != nil {
			return labelChange{}, err
		}
		change.add = append(change.add, id)
		change.remove = append(change.remove, "INBOX")
	}
	for _, name := range m.AddLabels {
		id, err := c.labelID(ctx, name)
		if err != nil {
			return labelChange{}, err
		}
		change.add = append(change.add, id)
	}
	for _, name := range m.RemoveLabels {
		id, err := c.labelID(ctx, name)
		if err != nil {
			return labelChange{}, err
		}
		change.remove = append(change.remove, id)
	}
	return change, nil
}

func (c *Client) ModifyMessages(ctx context.Context, ids []string, m provider.Modify) error {
	change, err := c.plan(ctx, m)
	if err != nil {
		return err
	}
	if len(change.add)+len(change.remove) > 0 {
		body := map[string]any{"ids": ids, "addLabelIds": change.add, "removeLabelIds": change.remove}
		if err := c.gmail.Do(ctx, http.MethodPost, "/users/me/messages/batchModify", nil, body, nil); err != nil {
			return err
		}
	}
	if change.trash {
		for _, id := range ids {
			if err := c.gmail.Do(ctx, http.MethodPost, "/users/me/messages/"+url.PathEscape(id)+"/trash", nil, nil, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
