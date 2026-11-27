package microsoft

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dovijoel/mail-mcp/internal/mailtext"
	"github.com/dovijoel/mail-mcp/internal/provider"
)

const (
	GraphBase     = "https://graph.microsoft.com/v1.0"
	summaryFields = "id,conversationId,subject,from,toRecipients,ccRecipients,receivedDateTime,bodyPreview,isRead,isDraft,hasAttachments,flag,categories,webLink,parentFolderId"
	earliest      = "1900-01-01T00:00:00Z"
)

type Client struct {
	graph provider.REST
	email string

	foldersOnce sync.Once
	folders     []mailFolder
	foldersErr  error
}

func New(httpClient *http.Client, email string) *Client {
	return NewWithBase(httpClient, email, GraphBase)
}

func NewWithBase(httpClient *http.Client, email, base string) *Client {
	return &Client{
		graph: provider.REST{
			Client: httpClient,
			Base:   base,
			Name:   "Outlook",
			Headers: map[string]string{
				"Prefer": `outlook.body-content-type="text", outlook.timezone="UTC", IdType="ImmutableId"`,
			},
		},
		email: strings.ToLower(email),
	}
}

type recipient struct {
	EmailAddress struct {
		Name    string `json:"name,omitempty"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

type itemBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type attachment struct {
	Type         string `json:"@odata.type"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	ContentType  string `json:"contentType"`
	Size         int64  `json:"size"`
	IsInline     bool   `json:"isInline"`
	ContentBytes string `json:"contentBytes"`
}

type message struct {
	ID               string      `json:"id"`
	ConversationID   string      `json:"conversationId"`
	Subject          string      `json:"subject"`
	BodyPreview      string      `json:"bodyPreview"`
	WebLink          string      `json:"webLink"`
	ParentFolderID   string      `json:"parentFolderId"`
	From             *recipient  `json:"from"`
	ToRecipients     []recipient `json:"toRecipients"`
	CcRecipients     []recipient `json:"ccRecipients"`
	BccRecipients    []recipient `json:"bccRecipients"`
	ReceivedDateTime string      `json:"receivedDateTime"`
	IsRead           bool        `json:"isRead"`
	HasAttachments   bool        `json:"hasAttachments"`
	Flag             struct {
		FlagStatus string `json:"flagStatus"`
	} `json:"flag"`
	Categories  []string     `json:"categories"`
	Body        itemBody     `json:"body"`
	Attachments []attachment `json:"attachments"`
}

type mailFolder struct {
	ID              string `json:"id"`
	DisplayName     string `json:"displayName"`
	UnreadItemCount int    `json:"unreadItemCount"`
	TotalItemCount  int    `json:"totalItemCount"`
	wellKnown       string
}

var wellKnownFolders = []struct {
	name  string
	graph string
}{
	{provider.FolderInbox, "inbox"},
	{provider.FolderSent, "sentitems"},
	{provider.FolderDrafts, "drafts"},
	{provider.FolderTrash, "deleteditems"},
	{provider.FolderSpam, "junkemail"},
	{provider.FolderArchive, "archive"},
}

func wellKnown(name string) string {
	for _, f := range wellKnownFolders {
		if f.name == name {
			return f.graph
		}
	}
	return ""
}

func address(r recipient) provider.Address {
	return provider.Address{Name: r.EmailAddress.Name, Email: strings.ToLower(r.EmailAddress.Address)}
}

func addresses(list []recipient) []provider.Address {
	if len(list) == 0 {
		return nil
	}
	out := make([]provider.Address, 0, len(list))
	for _, r := range list {
		out = append(out, address(r))
	}
	return out
}

func recipients(list []provider.Address) []recipient {
	out := make([]recipient, 0, len(list))
	for _, a := range list {
		var r recipient
		r.EmailAddress.Name, r.EmailAddress.Address = a.Name, a.Email
		out = append(out, r)
	}
	return out
}

func messagePath(id string) string {
	return "/me/messages/" + url.PathEscape(id)
}

func (c *Client) loadFolders(ctx context.Context) ([]mailFolder, error) {
	c.foldersOnce.Do(func() {
		type batchRequest struct {
			ID      string            `json:"id"`
			Method  string            `json:"method"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		}
		requests := []batchRequest{{ID: "all", Method: http.MethodGet, URL: "/me/mailFolders?$top=200&$select=id,displayName,unreadItemCount,totalItemCount", Headers: c.graph.Headers}}
		for _, f := range wellKnownFolders {
			requests = append(requests, batchRequest{ID: f.name, Method: http.MethodGet, URL: "/me/mailFolders/" + f.graph + "?$select=id", Headers: c.graph.Headers})
		}
		var batch struct {
			Responses []struct {
				ID     string `json:"id"`
				Status int    `json:"status"`
				Body   struct {
					ID    string       `json:"id"`
					Value []mailFolder `json:"value"`
				} `json:"body"`
			} `json:"responses"`
		}
		if c.foldersErr = c.graph.Do(ctx, http.MethodPost, "/$batch", nil, map[string]any{"requests": requests}, &batch); c.foldersErr != nil {
			return
		}
		known := map[string]string{}
		for _, r := range batch.Responses {
			switch {
			case r.ID == "all" && r.Status == http.StatusOK:
				c.folders = r.Body.Value
			case r.ID == "all":
				c.foldersErr = fmt.Errorf("Outlook answered %d when listing mail folders", r.Status)
			case r.Status == http.StatusOK:
				known[r.Body.ID] = r.ID
			}
		}
		for i := range c.folders {
			c.folders[i].wellKnown = known[c.folders[i].ID]
		}
	})
	return c.folders, c.foldersErr
}

func (c *Client) folderName(ctx context.Context, id string) string {
	folders, _ := c.loadFolders(ctx)
	for _, f := range folders {
		if f.ID == id {
			if f.wellKnown != "" {
				return f.wellKnown
			}
			return f.DisplayName
		}
	}
	return ""
}

func (c *Client) folderRef(ctx context.Context, name string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	if graph := wellKnown(normalized); graph != "" {
		return graph, nil
	}
	folders, err := c.loadFolders(ctx)
	if err != nil {
		return "", err
	}
	for _, f := range folders {
		if strings.EqualFold(f.DisplayName, name) || f.ID == name {
			return f.ID, nil
		}
	}
	return "", fmt.Errorf("Outlook has no top-level folder %q", name)
}

func (c *Client) summary(ctx context.Context, m message) provider.MessageSummary {
	received, _ := time.Parse(time.RFC3339, m.ReceivedDateTime)
	s := provider.MessageSummary{
		ID:             m.ID,
		ThreadID:       m.ConversationID,
		Subject:        m.Subject,
		To:             addresses(m.ToRecipients),
		Cc:             addresses(m.CcRecipients),
		Date:           received.UTC(),
		Snippet:        mailtext.Tidy(m.BodyPreview),
		Unread:         !m.IsRead,
		Flagged:        m.Flag.FlagStatus == "flagged",
		HasAttachments: m.HasAttachments,
		WebLink:        m.WebLink,
	}
	if m.From != nil {
		s.From = address(*m.From)
	}
	if name := c.folderName(ctx, m.ParentFolderID); name != "" {
		s.Folders = append(s.Folders, name)
	}
	s.Folders = append(s.Folders, m.Categories...)
	return s
}

func kqlTerm(value string) string {
	value = strings.TrimSpace(strings.NewReplacer(`"`, "", `\`, "", "(", "", ")", "").Replace(value))
	if strings.ContainsAny(value, " \t") {
		return "(" + value + ")"
	}
	return value
}

func usesSearch(q provider.MessageQuery) bool {
	return strings.TrimSpace(q.Text+q.From+q.To+q.Subject) != ""
}

func BuildSearch(q provider.MessageQuery) string {
	var terms []string
	add := func(prefix, value string) {
		if strings.TrimSpace(value) != "" {
			terms = append(terms, prefix+kqlTerm(value))
		}
	}
	add("from:", q.From)
	add("to:", q.To)
	add("subject:", q.Subject)
	if !q.After.IsZero() {
		terms = append(terms, "received>="+q.After.UTC().Format("2006-01-02"))
	}
	if !q.Before.IsZero() {
		terms = append(terms, "received<="+q.Before.UTC().Format("2006-01-02"))
	}
	if q.HasAttachment {
		terms = append(terms, "hasattachment:true")
	}
	if text := strings.TrimSpace(strings.NewReplacer(`"`, "", `\`, "").Replace(q.Text)); text != "" {
		terms = append(terms, text)
	}
	return `"` + strings.Join(terms, " ") + `"`
}

func BuildFilter(q provider.MessageQuery) string {
	after := earliest
	if !q.After.IsZero() {
		after = q.After.UTC().Format(time.RFC3339)
	}
	clauses := []string{"receivedDateTime ge " + after}
	if !q.Before.IsZero() {
		clauses = append(clauses, "receivedDateTime lt "+q.Before.UTC().Format(time.RFC3339))
	}
	if q.UnreadOnly {
		clauses = append(clauses, "isRead eq false")
	}
	if q.HasAttachment {
		clauses = append(clauses, "hasAttachments eq true")
	}
	return strings.Join(clauses, " and ")
}

func (c *Client) SearchMessages(ctx context.Context, q provider.MessageQuery) (provider.MessagePage, error) {
	var listing struct {
		Value    []message `json:"value"`
		NextLink string    `json:"@odata.nextLink"`
	}
	if q.PageToken != "" {
		if !strings.HasPrefix(q.PageToken, strings.TrimRight(c.graph.Base, "/")+"/") {
			return provider.MessagePage{}, fmt.Errorf("that page token did not come from this account")
		}
		if err := c.graph.Do(ctx, http.MethodGet, q.PageToken, nil, nil, &listing); err != nil {
			return provider.MessagePage{}, err
		}
	} else {
		path := "/me/messages"
		if q.Folder != "" {
			ref, err := c.folderRef(ctx, q.Folder)
			if err != nil {
				return provider.MessagePage{}, err
			}
			path = "/me/mailFolders/" + url.PathEscape(ref) + "/messages"
		}
		params := url.Values{"$select": {summaryFields}, "$top": {strconv.Itoa(q.Limit)}}
		if usesSearch(q) {
			params.Set("$search", BuildSearch(q))
		} else {
			params.Set("$filter", BuildFilter(q))
			params.Set("$orderby", "receivedDateTime desc")
		}
		if err := c.graph.Do(ctx, http.MethodGet, path, params, nil, &listing); err != nil {
			return provider.MessagePage{}, err
		}
	}
	page := provider.MessagePage{NextPageToken: listing.NextLink}
	for _, m := range listing.Value {
		s := c.summary(ctx, m)
		if !q.After.IsZero() && s.Date.Before(q.After) {
			continue
		}
		if !q.Before.IsZero() && !s.Date.Before(q.Before) {
			continue
		}
		if q.UnreadOnly && !s.Unread {
			continue
		}
		page.Messages = append(page.Messages, s)
	}
	return page, nil
}

func (c *Client) full(ctx context.Context, m message) provider.Message {
	text := m.Body.Content
	if strings.EqualFold(m.Body.ContentType, "html") {
		text = mailtext.FromHTML(text)
	} else {
		text = mailtext.Tidy(text)
	}
	out := provider.Message{MessageSummary: c.summary(ctx, m), Bcc: addresses(m.BccRecipients)}
	out.Body, out.BodyTruncated = provider.Truncate(text)
	for _, a := range m.Attachments {
		out.Attachments = append(out.Attachments, provider.Attachment{ID: a.ID, Name: a.Name, ContentType: a.ContentType, Size: a.Size, Inline: a.IsInline})
	}
	return out
}

func (c *Client) GetMessage(ctx context.Context, id string) (provider.Message, error) {
	params := url.Values{
		"$select": {summaryFields + ",bccRecipients,body"},
		"$expand": {"attachments($select=id,name,contentType,size,isInline)"},
	}
	var m message
	if err := c.graph.Do(ctx, http.MethodGet, messagePath(id), params, nil, &m); err != nil {
		return provider.Message{}, err
	}
	return c.full(ctx, m), nil
}

func (c *Client) GetThread(ctx context.Context, threadID string) ([]provider.Message, error) {
	params := url.Values{
		"$select": {summaryFields + ",bccRecipients,body"},
		"$filter": {"conversationId eq '" + strings.ReplaceAll(threadID, "'", "''") + "'"},
		"$top":    {"50"},
	}
	var listing struct {
		Value []message `json:"value"`
	}
	if err := c.graph.Do(ctx, http.MethodGet, "/me/messages", params, nil, &listing); err != nil {
		return nil, err
	}
	out := make([]provider.Message, 0, len(listing.Value))
	for _, m := range listing.Value {
		out = append(out, c.full(ctx, m))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
	return out, nil
}

func (c *Client) GetAttachment(ctx context.Context, messageID, attachmentID string) (provider.AttachmentContent, error) {
	var a attachment
	if err := c.graph.Do(ctx, http.MethodGet, messagePath(messageID)+"/attachments/"+url.PathEscape(attachmentID), nil, nil, &a); err != nil {
		return provider.AttachmentContent{}, err
	}
	if !strings.HasSuffix(a.Type, "fileAttachment") {
		return provider.AttachmentContent{}, fmt.Errorf("attachment %q is an attached item or a link, which has no file content", a.Name)
	}
	data, err := base64.StdEncoding.DecodeString(a.ContentBytes)
	if err != nil {
		return provider.AttachmentContent{}, fmt.Errorf("Outlook returned an attachment that could not be decoded: %w", err)
	}
	return provider.AttachmentContent{Name: a.Name, ContentType: a.ContentType, Data: data}, nil
}

func (c *Client) ListFolders(ctx context.Context) ([]provider.Folder, error) {
	folders, err := c.loadFolders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]provider.Folder, 0, len(folders))
	for _, f := range folders {
		folder := provider.Folder{ID: f.ID, Name: f.DisplayName, Unread: f.UnreadItemCount, Total: f.TotalItemCount}
		if f.wellKnown != "" {
			folder.Name, folder.System = f.wellKnown, true
		}
		out = append(out, folder)
	}
	return out, nil
}

func (c *Client) CreateDraft(ctx context.Context, compose provider.Compose) (provider.MessageRef, error) {
	var draft message
	if compose.ReplyToMessageID == "" {
		if len(compose.To)+len(compose.Cc)+len(compose.Bcc) == 0 {
			return provider.MessageRef{}, fmt.Errorf("the message has no recipients")
		}
		body := map[string]any{
			"subject":       compose.Subject,
			"body":          itemBody{ContentType: "Text", Content: compose.Body},
			"toRecipients":  recipients(compose.To),
			"ccRecipients":  recipients(compose.Cc),
			"bccRecipients": recipients(compose.Bcc),
		}
		if err := c.graph.Do(ctx, http.MethodPost, "/me/messages", nil, body, &draft); err != nil {
			return provider.MessageRef{}, err
		}
		return provider.MessageRef{ID: draft.ID, ThreadID: draft.ConversationID}, nil
	}

	action := "/createReply"
	if compose.ReplyAll {
		action = "/createReplyAll"
	}
	if err := c.graph.Do(ctx, http.MethodPost, messagePath(compose.ReplyToMessageID)+action, nil, map[string]string{"comment": compose.Body}, &draft); err != nil {
		return provider.MessageRef{}, err
	}
	overrides := map[string]any{}
	if compose.Subject != "" {
		overrides["subject"] = compose.Subject
	}
	if len(compose.To) > 0 {
		overrides["toRecipients"] = recipients(compose.To)
	}
	if len(compose.Cc) > 0 {
		overrides["ccRecipients"] = recipients(compose.Cc)
	}
	if len(compose.Bcc) > 0 {
		overrides["bccRecipients"] = recipients(compose.Bcc)
	}
	if len(overrides) > 0 {
		if err := c.graph.Do(ctx, http.MethodPatch, messagePath(draft.ID), nil, overrides, nil); err != nil {
			return provider.MessageRef{}, err
		}
	}
	return provider.MessageRef{ID: draft.ID, ThreadID: draft.ConversationID}, nil
}

func (c *Client) SendDraft(ctx context.Context, draftID string) (provider.MessageRef, error) {
	if err := c.graph.Do(ctx, http.MethodPost, messagePath(draftID)+"/send", nil, nil, nil); err != nil {
		return provider.MessageRef{}, err
	}
	return provider.MessageRef{ID: draftID}, nil
}

func (c *Client) Send(ctx context.Context, compose provider.Compose) (provider.MessageRef, error) {
	draft, err := c.CreateDraft(ctx, compose)
	if err != nil {
		return provider.MessageRef{}, err
	}
	if _, err := c.SendDraft(ctx, draft.ID); err != nil {
		return provider.MessageRef{}, fmt.Errorf("the message was saved as draft %s but not sent: %w", draft.ID, err)
	}
	return draft, nil
}

func mergeCategories(current, add, remove []string) []string {
	drop := map[string]bool{}
	for _, name := range remove {
		drop[strings.ToLower(name)] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, name := range append(append([]string{}, current...), add...) {
		key := strings.ToLower(name)
		if drop[key] || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func (c *Client) ModifyMessages(ctx context.Context, ids []string, m provider.Modify) error {
	destination := ""
	switch {
	case m.Trash:
		destination = "deleteditems"
	case m.MoveTo != "":
		ref, err := c.folderRef(ctx, m.MoveTo)
		if err != nil {
			return err
		}
		destination = ref
	case m.Archive:
		destination = "archive"
	}
	for _, id := range ids {
		patch := map[string]any{}
		if m.MarkRead != nil {
			patch["isRead"] = *m.MarkRead
		}
		if m.Flagged != nil {
			status := "notFlagged"
			if *m.Flagged {
				status = "flagged"
			}
			patch["flag"] = map[string]string{"flagStatus": status}
		}
		if len(m.AddLabels)+len(m.RemoveLabels) > 0 {
			var current message
			if err := c.graph.Do(ctx, http.MethodGet, messagePath(id), url.Values{"$select": {"id,categories"}}, nil, &current); err != nil {
				return err
			}
			patch["categories"] = mergeCategories(current.Categories, m.AddLabels, m.RemoveLabels)
		}
		if len(patch) > 0 {
			if err := c.graph.Do(ctx, http.MethodPatch, messagePath(id), nil, patch, nil); err != nil {
				return err
			}
		}
		if destination != "" {
			if err := c.graph.Do(ctx, http.MethodPost, messagePath(id)+"/move", nil, map[string]string{"destinationId": destination}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
