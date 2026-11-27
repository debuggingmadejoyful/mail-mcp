package provider

import (
	"context"
	"time"
)

const (
	FolderInbox   = "inbox"
	FolderSent    = "sent"
	FolderDrafts  = "drafts"
	FolderTrash   = "trash"
	FolderSpam    = "spam"
	FolderArchive = "archive"

	ResponseAccepted  = "accepted"
	ResponseDeclined  = "declined"
	ResponseTentative = "tentative"
	ResponseNone      = "none"

	ShowBusy = "busy"
	ShowFree = "free"

	MaxBodyChars = 40000
)

type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

type MessageSummary struct {
	ID             string    `json:"id"`
	ThreadID       string    `json:"thread_id,omitempty"`
	Subject        string    `json:"subject"`
	From           Address   `json:"from"`
	To             []Address `json:"to,omitempty"`
	Cc             []Address `json:"cc,omitempty"`
	Date           time.Time `json:"date"`
	Snippet        string    `json:"snippet,omitempty"`
	Unread         bool      `json:"unread"`
	Flagged        bool      `json:"flagged,omitempty"`
	HasAttachments bool      `json:"has_attachments,omitempty"`
	Folders        []string  `json:"folders,omitempty"`
	WebLink        string    `json:"web_link,omitempty"`
}

type Attachment struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	Inline      bool   `json:"inline,omitempty"`
}

type Message struct {
	MessageSummary
	Bcc           []Address    `json:"bcc,omitempty"`
	Body          string       `json:"body"`
	BodyTruncated bool         `json:"body_truncated,omitempty"`
	Attachments   []Attachment `json:"attachments,omitempty"`
}

type MessageQuery struct {
	Text          string
	From          string
	To            string
	Subject       string
	After         time.Time
	Before        time.Time
	UnreadOnly    bool
	HasAttachment bool
	Folder        string
	Limit         int
	PageToken     string
}

type MessagePage struct {
	Messages      []MessageSummary
	NextPageToken string
}

type Folder struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	System bool   `json:"system,omitempty"`
	Unread int    `json:"unread"`
	Total  int    `json:"total"`
}

type Compose struct {
	To               []Address
	Cc               []Address
	Bcc              []Address
	Subject          string
	Body             string
	ReplyToMessageID string
	ReplyAll         bool
}

type MessageRef struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id,omitempty"`
}

type Modify struct {
	MarkRead     *bool
	Flagged      *bool
	Archive      bool
	Trash        bool
	MoveTo       string
	AddLabels    []string
	RemoveLabels []string
}

type AttachmentContent struct {
	Name        string
	ContentType string
	Data        []byte
}

type Calendar struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Primary  bool   `json:"primary,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
	TimeZone string `json:"time_zone,omitempty"`
}

type Attendee struct {
	Address
	Response string `json:"response,omitempty"`
}

type Event struct {
	ID          string     `json:"id"`
	CalendarID  string     `json:"calendar_id,omitempty"`
	Title       string     `json:"title"`
	Start       string     `json:"start"`
	End         string     `json:"end"`
	AllDay      bool       `json:"all_day,omitempty"`
	Location    string     `json:"location,omitempty"`
	Description string     `json:"description,omitempty"`
	Organizer   *Address   `json:"organizer,omitempty"`
	Attendees   []Attendee `json:"attendees,omitempty"`
	MyResponse  string     `json:"my_response,omitempty"`
	Cancelled   bool       `json:"cancelled,omitempty"`
	ShowAs      string     `json:"show_as,omitempty"`
	MeetingURL  string     `json:"meeting_url,omitempty"`
	WebLink     string     `json:"web_link,omitempty"`
	Recurring   bool       `json:"recurring,omitempty"`
}

type EventQuery struct {
	CalendarID string
	From       time.Time
	To         time.Time
	Text       string
	Limit      int
}

type EventTime struct {
	Time time.Time
	Date string
}

func (t EventTime) AllDay() bool { return t.Date != "" }

type EventInput struct {
	Title       *string
	Start       *EventTime
	End         *EventTime
	Location    *string
	Description *string
	Attendees   *[]Address
	ShowAs      *string
	Notify      bool
}

type Provider interface {
	SearchMessages(ctx context.Context, q MessageQuery) (MessagePage, error)
	GetMessage(ctx context.Context, id string) (Message, error)
	GetThread(ctx context.Context, threadID string) ([]Message, error)
	GetAttachment(ctx context.Context, messageID, attachmentID string) (AttachmentContent, error)
	ListFolders(ctx context.Context) ([]Folder, error)

	CreateDraft(ctx context.Context, c Compose) (MessageRef, error)
	SendDraft(ctx context.Context, draftID string) (MessageRef, error)
	Send(ctx context.Context, c Compose) (MessageRef, error)
	ModifyMessages(ctx context.Context, ids []string, m Modify) error

	ListCalendars(ctx context.Context) ([]Calendar, error)
	ListEvents(ctx context.Context, q EventQuery) ([]Event, error)
	GetEvent(ctx context.Context, calendarID, eventID string) (Event, error)
	CreateEvent(ctx context.Context, calendarID string, in EventInput) (Event, error)
	UpdateEvent(ctx context.Context, calendarID, eventID string, in EventInput) (Event, error)
	DeleteEvent(ctx context.Context, calendarID, eventID string, notify bool) error
	RespondToEvent(ctx context.Context, calendarID, eventID, response, comment string) error
}

func Truncate(body string) (string, bool) {
	runes := []rune(body)
	if len(runes) <= MaxBodyChars {
		return body, false
	}
	return string(runes[:MaxBodyChars]), true
}
