package mailtext

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime"
	"net/mail"
	"strings"

	"github.com/dovijoel/mail-mcp/internal/provider"
)

func ParseAddresses(list string) []provider.Address {
	if strings.TrimSpace(list) == "" {
		return nil
	}
	parsed, err := mail.ParseAddressList(list)
	if err != nil {
		return fallbackAddresses(list)
	}
	out := make([]provider.Address, 0, len(parsed))
	for _, a := range parsed {
		out = append(out, provider.Address{Name: a.Name, Email: strings.ToLower(a.Address)})
	}
	return out
}

func fallbackAddresses(list string) []provider.Address {
	var out []provider.Address
	for _, part := range strings.Split(list, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, email := "", part
		if open := strings.LastIndex(part, "<"); open >= 0 && strings.HasSuffix(part, ">") {
			name = strings.Trim(strings.TrimSpace(part[:open]), `"`)
			email = part[open+1 : len(part)-1]
		}
		out = append(out, provider.Address{Name: name, Email: strings.ToLower(strings.TrimSpace(email))})
	}
	return out
}

func ParseAddress(value string) provider.Address {
	if list := ParseAddresses(value); len(list) > 0 {
		return list[0]
	}
	return provider.Address{}
}

func ValidEmail(email string) bool {
	parsed, err := mail.ParseAddress(email)
	return err == nil && parsed.Address == email && !strings.ContainsAny(email, "\r\n")
}

func FormatAddresses(list []provider.Address) string {
	formatted := make([]string, 0, len(list))
	for _, a := range list {
		formatted = append(formatted, (&mail.Address{Name: a.Name, Address: a.Email}).String())
	}
	return strings.Join(formatted, ", ")
}

type Headers struct {
	From       provider.Address
	To         []provider.Address
	Cc         []provider.Address
	Bcc        []provider.Address
	Subject    string
	InReplyTo  string
	References string
}

func singleLine(value string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("\r", " ", "\n", " ").Replace(value)), " ")
}

func BuildRFC822(h Headers, body string) []byte {
	var out bytes.Buffer
	header := func(name, value string) {
		if value != "" {
			fmt.Fprintf(&out, "%s: %s\r\n", name, value)
		}
	}
	if h.From.Email != "" {
		header("From", FormatAddresses([]provider.Address{h.From}))
	}
	header("To", FormatAddresses(h.To))
	header("Cc", FormatAddresses(h.Cc))
	header("Bcc", FormatAddresses(h.Bcc))
	header("Subject", mime.QEncoding.Encode("utf-8", singleLine(h.Subject)))
	header("In-Reply-To", singleLine(h.InReplyTo))
	header("References", singleLine(h.References))
	header("MIME-Version", "1.0")
	header("Content-Type", `text/plain; charset="utf-8"`)
	header("Content-Transfer-Encoding", "base64")
	out.WriteString("\r\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")))
	for len(encoded) > 76 {
		out.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	out.WriteString(encoded + "\r\n")
	return out.Bytes()
}

func ReplySubject(original string) string {
	trimmed := strings.TrimSpace(original)
	if strings.HasPrefix(strings.ToLower(trimmed), "re:") {
		return trimmed
	}
	return "Re: " + trimmed
}
