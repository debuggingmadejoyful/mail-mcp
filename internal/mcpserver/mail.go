package mcpserver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dovijoel/mail-mcp/internal/mailtext"
	"github.com/dovijoel/mail-mcp/internal/provider"
)

const (
	defaultMailLimit   = 10
	maxMailLimit       = 50
	maxInlineTextBytes = 200 << 10
	threadBodyBudget   = 60000
	minThreadBodyChars = 1500
	maxAttachmentBytes = 25 << 20
)

type listAccountsIn struct{}

type accountsResult struct {
	Accounts    []Account `json:"accounts"`
	AccountsURL string    `json:"accounts_url,omitempty"`
}

func (s *Server) listAccounts(ctx context.Context, _ *mcp.CallToolRequest, _ listAccountsIn) (*mcp.CallToolResult, accountsResult, error) {
	accounts, err := s.directory.Accounts(ctx)
	if err != nil {
		return nil, accountsResult{}, fmt.Errorf("listing accounts: %w", err)
	}
	if accounts == nil {
		accounts = []Account{}
	}
	return nil, accountsResult{Accounts: accounts, AccountsURL: s.accountsURL}, nil
}

func parseMoment(field, value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	if parsed, err := time.Parse("2006-01-02", value); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("%s must be a date such as 2026-11-25 or a time with an offset such as 2026-11-25T09:00:00+02:00, got %q", field, value)
}

type searchMailIn struct {
	Accounts      []string `json:"accounts,omitempty" jsonschema:"Labels of the accounts to search. Leave out to search every connected account"`
	Query         string   `json:"query,omitempty" jsonschema:"Plain words to look for in the message"`
	From          string   `json:"from,omitempty" jsonschema:"Sender address or name"`
	To            string   `json:"to,omitempty" jsonschema:"Recipient address or name"`
	Subject       string   `json:"subject,omitempty" jsonschema:"Words in the subject"`
	After         string   `json:"after,omitempty" jsonschema:"Only mail received at or after this date (2026-11-25, read as midnight UTC) or time with offset (2026-11-25T09:00:00+02:00)"`
	Before        string   `json:"before,omitempty" jsonschema:"Only mail received before this date or time, in the same formats as after"`
	UnreadOnly    bool     `json:"unread_only,omitempty" jsonschema:"Only unread mail"`
	HasAttachment bool     `json:"has_attachment,omitempty" jsonschema:"Only mail with attachments"`
	Folder        string   `json:"folder,omitempty" jsonschema:"inbox, sent, drafts, archive, trash, spam, or a folder or label name from list_folders. Leave out to search all mail"`
	Limit         int      `json:"limit,omitempty" jsonschema:"Most messages to return per account, 1 to 50 (default 10)"`
	PageToken     string   `json:"page_token,omitempty" jsonschema:"A next_page_tokens value from an earlier call with the same filters. Needs accounts to name exactly that one account"`
}

type foundMessage struct {
	Account string `json:"account"`
	provider.MessageSummary
}

type searchMailResult struct {
	Messages       []foundMessage    `json:"messages"`
	NextPageTokens map[string]string `json:"next_page_tokens,omitempty"`
	Errors         []AccountError    `json:"errors,omitempty"`
}

func (s *Server) searchMail(ctx context.Context, _ *mcp.CallToolRequest, in searchMailIn) (*mcp.CallToolResult, searchMailResult, error) {
	after, err := parseMoment("after", in.After)
	if err != nil {
		return nil, searchMailResult{}, err
	}
	before, err := parseMoment("before", in.Before)
	if err != nil {
		return nil, searchMailResult{}, err
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultMailLimit
	}
	if limit < 1 || limit > maxMailLimit {
		return nil, searchMailResult{}, fmt.Errorf("limit must be 1 to %d, got %d", maxMailLimit, in.Limit)
	}
	accounts, err := s.several(ctx, in.Accounts)
	if err != nil {
		return nil, searchMailResult{}, err
	}
	if in.PageToken != "" && (len(in.Accounts) != 1 || len(accounts) != 1) {
		return nil, searchMailResult{}, fmt.Errorf("page_token belongs to one account, so name exactly that account in accounts")
	}
	query := provider.MessageQuery{
		Text: in.Query, From: in.From, To: in.To, Subject: in.Subject,
		After: after, Before: before, UnreadOnly: in.UnreadOnly, HasAttachment: in.HasAttachment,
		Folder: strings.TrimSpace(in.Folder), Limit: limit, PageToken: in.PageToken,
	}
	results := fanOut(ctx, s, accounts, func(ctx context.Context, _ Account, client provider.Provider) (provider.MessagePage, error) {
		return client.SearchMessages(ctx, query)
	})
	if err := allFailed(results); err != nil {
		return nil, searchMailResult{}, err
	}
	out := searchMailResult{Messages: []foundMessage{}, Errors: failures(results)}
	for _, r := range results {
		if r.err != nil {
			continue
		}
		for _, m := range r.value.Messages {
			out.Messages = append(out.Messages, foundMessage{Account: r.account.Label, MessageSummary: m})
		}
		if r.value.NextPageToken != "" {
			if out.NextPageTokens == nil {
				out.NextPageTokens = map[string]string{}
			}
			out.NextPageTokens[r.account.Label] = r.value.NextPageToken
		}
	}
	sort.SliceStable(out.Messages, func(i, j int) bool { return out.Messages[i].Date.After(out.Messages[j].Date) })
	return nil, out, nil
}

type getMessageIn struct {
	Account   string `json:"account,omitempty" jsonschema:"Label of the account the message is in. Optional while exactly one account is connected"`
	MessageID string `json:"message_id" jsonschema:"The id of the message, from search_mail or get_thread"`
}

type messageResult struct {
	Account string `json:"account"`
	provider.Message
}

func (s *Server) getMessage(ctx context.Context, _ *mcp.CallToolRequest, in getMessageIn) (*mcp.CallToolResult, messageResult, error) {
	if strings.TrimSpace(in.MessageID) == "" {
		return nil, messageResult{}, fmt.Errorf("message_id is required")
	}
	account, client, err := s.one(ctx, in.Account, false)
	if err != nil {
		return nil, messageResult{}, err
	}
	message, err := client.GetMessage(ctx, in.MessageID)
	if err != nil {
		return nil, messageResult{}, err
	}
	return nil, messageResult{Account: account.Label, Message: message}, nil
}

type getThreadIn struct {
	Account  string `json:"account,omitempty" jsonschema:"Label of the account the conversation is in. Optional while exactly one account is connected"`
	ThreadID string `json:"thread_id" jsonschema:"The thread_id of any message in the conversation"`
}

type threadResult struct {
	Account  string             `json:"account"`
	Messages []provider.Message `json:"messages"`
}

func (s *Server) getThread(ctx context.Context, _ *mcp.CallToolRequest, in getThreadIn) (*mcp.CallToolResult, threadResult, error) {
	if strings.TrimSpace(in.ThreadID) == "" {
		return nil, threadResult{}, fmt.Errorf("thread_id is required")
	}
	account, client, err := s.one(ctx, in.Account, false)
	if err != nil {
		return nil, threadResult{}, err
	}
	messages, err := client.GetThread(ctx, in.ThreadID)
	if err != nil {
		return nil, threadResult{}, err
	}
	if messages == nil {
		messages = []provider.Message{}
	}
	fitThread(messages)
	return nil, threadResult{Account: account.Label, Messages: messages}, nil
}

func fitThread(messages []provider.Message) {
	total := 0
	for _, m := range messages {
		total += len([]rune(m.Body))
	}
	if total <= threadBodyBudget {
		return
	}
	share := threadBodyBudget / len(messages)
	if share < minThreadBodyChars {
		share = minThreadBodyChars
	}
	for i := range messages {
		if body := []rune(messages[i].Body); len(body) > share {
			messages[i].Body = string(body[:share])
			messages[i].BodyTruncated = true
		}
	}
}

type getAttachmentIn struct {
	Account      string `json:"account,omitempty" jsonschema:"Label of the account the message is in. Optional while exactly one account is connected"`
	MessageID    string `json:"message_id" jsonschema:"The id of the message holding the attachment"`
	AttachmentID string `json:"attachment_id" jsonschema:"The id of the attachment, from get_message"`
}

type attachmentResult struct {
	Account     string `json:"account"`
	Name        string `json:"name"`
	ContentType string `json:"content_type,omitempty"`
	Size        int    `json:"size"`
	Text        string `json:"text,omitempty"`
	URL         string `json:"url,omitempty"`
}

func readableAsText(contentType string, data []byte) bool {
	if len(data) > maxInlineTextBytes || !utf8.Valid(data) {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if strings.HasPrefix(kind, "text/") {
		return true
	}
	switch kind {
	case "application/json", "application/xml", "application/csv", "application/x-yaml", "application/yaml":
		return true
	}
	return strings.HasSuffix(kind, "+json") || strings.HasSuffix(kind, "+xml")
}

func (s *Server) getAttachment(ctx context.Context, _ *mcp.CallToolRequest, in getAttachmentIn) (*mcp.CallToolResult, attachmentResult, error) {
	if strings.TrimSpace(in.MessageID) == "" || strings.TrimSpace(in.AttachmentID) == "" {
		return nil, attachmentResult{}, fmt.Errorf("message_id and attachment_id are required")
	}
	account, client, err := s.one(ctx, in.Account, false)
	if err != nil {
		return nil, attachmentResult{}, err
	}
	content, err := client.GetAttachment(ctx, in.MessageID, in.AttachmentID)
	if err != nil {
		return nil, attachmentResult{}, err
	}
	if len(content.Data) > maxAttachmentBytes {
		return nil, attachmentResult{}, fmt.Errorf("the attachment is %d MB, over the %d MB this server hands out", len(content.Data)>>20, maxAttachmentBytes>>20)
	}
	out := attachmentResult{Account: account.Label, Name: content.Name, ContentType: content.ContentType, Size: len(content.Data)}
	switch {
	case strings.HasPrefix(strings.ToLower(content.ContentType), "text/html") && len(content.Data) <= maxInlineTextBytes:
		out.Text = mailtext.FromHTML(string(content.Data))
	case readableAsText(content.ContentType, content.Data):
		out.Text = string(content.Data)
	}
	if s.files != nil {
		link, err := s.files.Save(content.Name, content.Data)
		if err != nil {
			return nil, attachmentResult{}, fmt.Errorf("storing the attachment for download: %w", err)
		}
		out.URL = link
	}
	if out.Text == "" && out.URL == "" {
		return nil, attachmentResult{}, fmt.Errorf("the attachment %q is not text and this server has nowhere to offer it for download", content.Name)
	}
	return nil, out, nil
}

type listFoldersIn struct {
	Account string `json:"account,omitempty" jsonschema:"Label of the account. Optional while exactly one account is connected"`
}

type foldersResult struct {
	Account string            `json:"account"`
	Folders []provider.Folder `json:"folders"`
}

func (s *Server) listFolders(ctx context.Context, _ *mcp.CallToolRequest, in listFoldersIn) (*mcp.CallToolResult, foldersResult, error) {
	account, client, err := s.one(ctx, in.Account, false)
	if err != nil {
		return nil, foldersResult{}, err
	}
	folders, err := client.ListFolders(ctx)
	if err != nil {
		return nil, foldersResult{}, err
	}
	if folders == nil {
		folders = []provider.Folder{}
	}
	return nil, foldersResult{Account: account.Label, Folders: folders}, nil
}

type composeIn struct {
	Account          string   `json:"account" jsonschema:"Label of the account to write from, as returned by list_accounts"`
	To               []string `json:"to,omitempty" jsonschema:"Recipients, each an address or Name <address>. May be left out for a reply"`
	Cc               []string `json:"cc,omitempty" jsonschema:"Copied recipients"`
	Bcc              []string `json:"bcc,omitempty" jsonschema:"Blind-copied recipients"`
	Subject          string   `json:"subject,omitempty" jsonschema:"Subject line. May be left out for a reply"`
	Body             string   `json:"body,omitempty" jsonschema:"The message as plain text"`
	ReplyToMessageID string   `json:"reply_to_message_id,omitempty" jsonschema:"Id of the message this replies to, which keeps it in the same conversation"`
	ReplyAll         bool     `json:"reply_all,omitempty" jsonschema:"For a reply with no to given, also address everyone on the original"`
}

func recipientList(field string, values []string) ([]provider.Address, error) {
	var out []provider.Address
	for _, value := range values {
		parsed := mailtext.ParseAddresses(value)
		if len(parsed) == 0 && strings.TrimSpace(value) != "" {
			return nil, fmt.Errorf("%s holds %q, which is not an email address", field, value)
		}
		for _, a := range parsed {
			if !mailtext.ValidEmail(a.Email) {
				return nil, fmt.Errorf("%s holds %q, which is not an email address", field, value)
			}
			out = append(out, a)
		}
	}
	return out, nil
}

func (in composeIn) compose() (provider.Compose, error) {
	to, err := recipientList("to", in.To)
	if err != nil {
		return provider.Compose{}, err
	}
	cc, err := recipientList("cc", in.Cc)
	if err != nil {
		return provider.Compose{}, err
	}
	bcc, err := recipientList("bcc", in.Bcc)
	if err != nil {
		return provider.Compose{}, err
	}
	if strings.TrimSpace(in.Body) == "" {
		return provider.Compose{}, fmt.Errorf("body is required")
	}
	if in.ReplyToMessageID == "" {
		if len(to)+len(cc)+len(bcc) == 0 {
			return provider.Compose{}, fmt.Errorf("give at least one recipient in to, cc or bcc")
		}
		if strings.TrimSpace(in.Subject) == "" {
			return provider.Compose{}, fmt.Errorf("subject is required for a new message")
		}
	}
	return provider.Compose{
		To: to, Cc: cc, Bcc: bcc, Subject: strings.TrimSpace(in.Subject), Body: in.Body,
		ReplyToMessageID: strings.TrimSpace(in.ReplyToMessageID), ReplyAll: in.ReplyAll,
	}, nil
}

type draftResult struct {
	Account  string `json:"account"`
	DraftID  string `json:"draft_id"`
	ThreadID string `json:"thread_id,omitempty"`
}

func (s *Server) createDraft(ctx context.Context, _ *mcp.CallToolRequest, in composeIn) (*mcp.CallToolResult, draftResult, error) {
	compose, err := in.compose()
	if err != nil {
		return nil, draftResult{}, err
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, draftResult{}, err
	}
	ref, err := client.CreateDraft(ctx, compose)
	if err != nil {
		return nil, draftResult{}, err
	}
	return nil, draftResult{Account: account.Label, DraftID: ref.ID, ThreadID: ref.ThreadID}, nil
}

type sendMailIn struct {
	composeIn
	DraftID string `json:"draft_id,omitempty" jsonschema:"Send this existing draft instead of writing a new message. Leave the other message fields out"`
}

type sentResult struct {
	Account   string `json:"account"`
	Sent      bool   `json:"sent"`
	MessageID string `json:"message_id,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
}

func (s *Server) sendMail(ctx context.Context, _ *mcp.CallToolRequest, in sendMailIn) (*mcp.CallToolResult, sentResult, error) {
	draftID := strings.TrimSpace(in.DraftID)
	var compose provider.Compose
	if draftID == "" {
		built, err := in.compose()
		if err != nil {
			return nil, sentResult{}, err
		}
		compose = built
	} else if in.Body != "" || in.Subject != "" || len(in.To)+len(in.Cc)+len(in.Bcc) > 0 || in.ReplyToMessageID != "" {
		return nil, sentResult{}, fmt.Errorf("give either draft_id or a message to write, not both")
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, sentResult{}, err
	}
	var ref provider.MessageRef
	if draftID != "" {
		ref, err = client.SendDraft(ctx, draftID)
	} else {
		ref, err = client.Send(ctx, compose)
	}
	if err != nil {
		return nil, sentResult{}, err
	}
	return nil, sentResult{Account: account.Label, Sent: true, MessageID: ref.ID, ThreadID: ref.ThreadID}, nil
}

type modifyMailIn struct {
	Account      string   `json:"account" jsonschema:"Label of the account the messages are in, as returned by list_accounts"`
	MessageIDs   []string `json:"message_ids" jsonschema:"Ids of the messages to change, at most 50"`
	MarkRead     *bool    `json:"mark_read,omitempty" jsonschema:"true marks the messages read, false marks them unread"`
	Flagged      *bool    `json:"flagged,omitempty" jsonschema:"true flags or stars the messages, false clears it"`
	Archive      bool     `json:"archive,omitempty" jsonschema:"Take the messages out of the inbox and keep them"`
	Trash        bool     `json:"trash,omitempty" jsonschema:"Move the messages to the trash"`
	MoveTo       string   `json:"move_to,omitempty" jsonschema:"Move the messages to inbox, archive, trash, spam, or a folder or label name from list_folders"`
	AddLabels    []string `json:"add_labels,omitempty" jsonschema:"Gmail labels or Outlook categories to add"`
	RemoveLabels []string `json:"remove_labels,omitempty" jsonschema:"Gmail labels or Outlook categories to remove"`
}

type modifyResult struct {
	Account  string `json:"account"`
	Modified int    `json:"modified"`
}

func (s *Server) modifyMail(ctx context.Context, _ *mcp.CallToolRequest, in modifyMailIn) (*mcp.CallToolResult, modifyResult, error) {
	var ids []string
	for _, id := range in.MessageIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 || len(ids) > maxMailLimit {
		return nil, modifyResult{}, fmt.Errorf("message_ids must hold 1 to %d ids", maxMailLimit)
	}
	change := provider.Modify{
		MarkRead: in.MarkRead, Flagged: in.Flagged, Archive: in.Archive, Trash: in.Trash,
		MoveTo: strings.TrimSpace(in.MoveTo), AddLabels: in.AddLabels, RemoveLabels: in.RemoveLabels,
	}
	destinations := 0
	for _, chosen := range []bool{change.Archive, change.Trash, change.MoveTo != ""} {
		if chosen {
			destinations++
		}
	}
	if destinations > 1 {
		return nil, modifyResult{}, fmt.Errorf("choose one of archive, trash and move_to")
	}
	if destinations == 0 && change.MarkRead == nil && change.Flagged == nil && len(change.AddLabels)+len(change.RemoveLabels) == 0 {
		return nil, modifyResult{}, fmt.Errorf("say what to change: mark_read, flagged, archive, trash, move_to, add_labels or remove_labels")
	}
	account, client, err := s.one(ctx, in.Account, true)
	if err != nil {
		return nil, modifyResult{}, err
	}
	if err := client.ModifyMessages(ctx, ids, change); err != nil {
		return nil, modifyResult{}, err
	}
	return nil, modifyResult{Account: account.Label, Modified: len(ids)}, nil
}
