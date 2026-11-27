package mailtext

import (
	"strings"
	"testing"

	"github.com/dovijoel/mail-mcp/internal/provider"
)

func TestFromHTMLKeepsTextAndLinksAndDropsScriptsAndStyles(t *testing.T) {
	source := `<html><head><title>T</title><style>p{color:red}</style></head><body>
<p>Hello&nbsp;<b>Dovi</b>,</p><div>Your invoice is <a href="https://pay.example/inv/1">here</a>.</div>
<script>steal()</script><ul><li>One</li><li>Two</li></ul>
<a href="https://same.example">https://same.example</a> <a href="mailto:x@example.com">mail</a>
<table><tr><td>A</td><td>B</td></tr></table></body></html>`
	got := FromHTML(source)
	want := "Hello Dovi,\n\nYour invoice is here <https://pay.example/inv/1>.\n\nOne\n\nTwo\n\nhttps://same.example mail\n\nA B"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestAddressParsingHandlesNamesAndMalformedLists(t *testing.T) {
	list := ParseAddresses(`"Smith, Alice" <ALICE@Example.com>, bob@example.com`)
	if len(list) != 2 || list[0].Name != "Smith, Alice" || list[0].Email != "alice@example.com" || list[1].Email != "bob@example.com" {
		t.Fatalf("%+v", list)
	}
	if fallback := ParseAddresses("Undisclosed <broken@@example.com>, ok@example.com"); len(fallback) != 2 || fallback[1].Email != "ok@example.com" {
		t.Fatalf("fallback: %+v", fallback)
	}
	if ParseAddresses("  ") != nil {
		t.Fatal("blank list should be empty")
	}
	for _, bad := range []string{"", "nobody", "a@b.com\r\nBcc: x@y.com", "Name <a@b.com>"} {
		if ValidEmail(bad) {
			t.Errorf("%q accepted as an address", bad)
		}
	}
	if !ValidEmail("a.b+tag@example.co.za") {
		t.Fatal("a plain address was rejected")
	}
}

func TestBuiltMessageEncodesNonASCIIHeadersAndWrapsTheBody(t *testing.T) {
	raw := string(BuildRFC822(Headers{
		To:      []provider.Address{{Name: "Zoë", Email: "zoe@example.com"}},
		Subject: "Café — menu",
	}, strings.Repeat("long line ", 30)))
	head, body, _ := strings.Cut(raw, "\r\n\r\n")
	if !strings.Contains(head, "Subject: =?utf-8?q?Caf=C3=A9_=E2=80=94_menu?=") || !strings.Contains(head, "To: =?utf-8?q?Zo=C3=AB?= <zoe@example.com>") {
		t.Fatalf("headers:\n%s", head)
	}
	if strings.Contains(head, "Cc:") || strings.Contains(head, "In-Reply-To:") {
		t.Fatalf("empty headers were written:\n%s", head)
	}
	for _, line := range strings.Split(strings.TrimRight(body, "\r\n"), "\r\n") {
		if len(line) > 76 {
			t.Fatalf("body line of %d characters", len(line))
		}
	}
	if ReplySubject("RE: Lunch") != "RE: Lunch" || ReplySubject(" Lunch ") != "Re: Lunch" {
		t.Fatal("reply subject")
	}
}
