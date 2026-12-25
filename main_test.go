package main

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseAliasesRaw(t *testing.T) {
	out := `# comment
support@example.com admin@example.com
sales@example.com admin@example.com, jane@example.com

@example.com postmaster@example.com
`
	want := []alias{
		{address: "support@example.com", recipients: []string{"admin@example.com"}},
		{address: "sales@example.com", recipients: []string{"admin@example.com", "jane@example.com"}},
		{address: "@example.com", recipients: []string{"postmaster@example.com"}},
	}
	got := parseAliases(out)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseAliases() = %#v, want %#v", got, want)
	}
}

func TestParseAliasesSetupFormat(t *testing.T) {
	out := `* support@example.com admin@example.com

* sales@example.com admin@example.com
`
	want := []alias{
		{address: "support@example.com", recipients: []string{"admin@example.com"}},
		{address: "sales@example.com", recipients: []string{"admin@example.com"}},
	}
	got := parseAliases(out)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseAliases() = %#v, want %#v", got, want)
	}
}

func TestParseAliasesEmpty(t *testing.T) {
	for _, out := range []string{"", "# only comments\n", "\n\n"} {
		if got := parseAliases(out); len(got) != 0 {
			t.Errorf("parseAliases(%q) = %#v, want no aliases", out, got)
		}
	}
}

func TestFilterAliases(t *testing.T) {
	aliases := []alias{
		{address: "a@example.com", recipients: []string{"admin@example.com"}},
		{address: "b@example.com", recipients: []string{"jane@example.com", "admin@example.com"}},
		{address: "c@example.com", recipients: []string{"jane@example.com"}},
	}
	got := filterAliases(aliases, "admin")
	want := []alias{aliases[0], aliases[1]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("filterAliases() = %#v, want %#v", got, want)
	}
}

func TestRenderAliasPage(t *testing.T) {
	var aliases []alias
	for i := 0; i < 25; i++ {
		aliases = append(aliases, alias{address: fmt.Sprintf("alias%02d@example.com", i), recipients: []string{"admin@example.com"}})
	}

	text, nav, shown, total := renderAliasPage(aliases, 0, "")
	if total != 3 {
		t.Errorf("total pages = %d, want 3", total)
	}
	if shown != 0 {
		t.Errorf("shown page = %d, want 0", shown)
	}
	if !strings.Contains(text, "25 alias(es) · page 1/3:") {
		t.Errorf("unexpected header: %q", text)
	}
	if got := strings.Count(text, "•"); got != 10 {
		t.Errorf("page 0 lists %d aliases, want 10", got)
	}
	if len(nav) != 2 {
		t.Errorf("page 0 nav has %d buttons, want 2 (indicator + next)", len(nav))
	}

	// Out-of-range pages are clamped to the last page.
	_, _, shown, _ = renderAliasPage(aliases, 99, "")
	if shown != 2 {
		t.Errorf("clamped page = %d, want 2", shown)
	}

	_, nav, _, _ = renderAliasPage(aliases, 1, "")
	if len(nav) != 3 {
		t.Errorf("page 1 nav has %d buttons, want 3 (prev + indicator + next)", len(nav))
	}

	text, nav, _, _ = renderAliasPage(aliases, 2, "")
	if got := strings.Count(text, "•"); got != 5 {
		t.Errorf("last page lists %d aliases, want 5", got)
	}
	if len(nav) != 2 {
		t.Errorf("last page nav has %d buttons, want 2 (prev + indicator)", len(nav))
	}
}

func TestRenderAliasPageEmpty(t *testing.T) {
	text, nav, shown, total := renderAliasPage(nil, 0, "")
	if text != "No aliases configured." {
		t.Errorf("text = %q, want %q", text, "No aliases configured.")
	}
	if nav != nil {
		t.Errorf("nav = %#v, want nil", nav)
	}
	if shown != 0 || total != 1 {
		t.Errorf("shown/total = %d/%d, want 0/1", shown, total)
	}
}

func TestRenderAliasPageFilter(t *testing.T) {
	aliases := []alias{
		{address: "a@example.com", recipients: []string{"admin@example.com"}},
		{address: "b@example.com", recipients: []string{"jane@example.com"}},
	}
	text, _, _, _ := renderAliasPage(aliases, 0, "admin")
	if !strings.Contains(text, "2 alias(es) for <b>admin</b> · page 1/1:") {
		t.Errorf("unexpected filtered header: %q", text)
	}
}

func TestNormalizeLocalPart(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{in: "support", want: "support", ok: true},
		{in: "Support@EXAMPLE.com", want: "support", ok: true},
		{in: "first.name", want: "first.name", ok: true},
		{in: "-bad", ok: false},
		{in: "bad space", ok: false},
		{in: "bad@bad@bad", ok: false},
	}
	for _, tt := range tests {
		got, err := normalizeLocalPart(tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("normalizeLocalPart(%q) error = %v, want ok=%v", tt.in, err, tt.ok)
			continue
		}
		if err == nil && got != tt.want {
			t.Errorf("normalizeLocalPart(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestClamp(t *testing.T) {
	tests := []struct {
		n, lo, hi, want int
	}{
		{n: 0, lo: 0, hi: 2, want: 0},
		{n: -1, lo: 0, hi: 2, want: 0},
		{n: 5, lo: 0, hi: 2, want: 2},
		{n: 2, lo: 0, hi: 2, want: 2},
	}
	for _, tt := range tests {
		if got := clamp(tt.n, tt.lo, tt.hi); got != tt.want {
			t.Errorf("clamp(%d, %d, %d) = %d, want %d", tt.n, tt.lo, tt.hi, got, tt.want)
		}
	}
}

// fakeDockerExec replaces dockerExec for the duration of a test. It returns
// canned output based on which database the command touches, so tests can
// simulate the account and alias files independently.
func fakeDockerExec(t *testing.T, accounts, aliases string, accountsMissing bool) {
	t.Helper()
	saved := dockerExec
	t.Cleanup(func() { dockerExec = saved })
	dockerExec = func(args ...string) (string, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.Contains(cmd, accountsFile):
			if accountsMissing {
				return "", fmt.Errorf("exit status 1")
			}
			return accounts, nil
		case strings.Contains(cmd, aliasFile):
			return aliases, nil
		default:
			return "", fmt.Errorf("unexpected command: %s", cmd)
		}
	}
}

func TestReadAccounts(t *testing.T) {
	fakeDockerExec(t, "admin@example.com|{SHA512-CRYPT}abc\n# comment\nJane@Example.com|xyz\n", "", false)
	got, err := readAccounts()
	if err != nil {
		t.Fatalf("readAccounts() error = %v", err)
	}
	want := map[string]bool{"admin@example.com": true, "jane@example.com": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("readAccounts() = %#v, want %#v", got, want)
	}
}

func TestReadAccountsMissingFile(t *testing.T) {
	fakeDockerExec(t, "", "", true)
	if _, err := readAccounts(); err == nil {
		t.Error("readAccounts() error = nil, want error for missing database")
	}
}

func TestMailboxExists(t *testing.T) {
	tests := []struct {
		name     string
		accounts string
		aliases  string
		addr     string
		want     bool
	}{
		{
			name:     "account",
			accounts: "admin@example.com|hash\n",
			addr:     "admin@example.com",
			want:     true,
		},
		{
			name:    "alias chain",
			aliases: "sales@example.com admin@example.com\n",
			addr:    "sales@example.com",
			want:    true,
		},
		{
			name:    "case insensitive",
			aliases: "Sales@Example.com admin@example.com\n",
			addr:    "sales@example.com",
			want:    true,
		},
		{
			name:     "neither",
			accounts: "admin@example.com|hash\n",
			aliases:  "sales@example.com admin@example.com\n",
			addr:     "ghost@example.com",
			want:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDockerExec(t, tt.accounts, tt.aliases, false)
			got, err := mailboxExists(tt.addr)
			if err != nil {
				t.Fatalf("mailboxExists(%q) error = %v", tt.addr, err)
			}
			if got != tt.want {
				t.Errorf("mailboxExists(%q) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
}

func TestMailboxExistsMissingDatabase(t *testing.T) {
	fakeDockerExec(t, "", "", true)
	if _, err := mailboxExists("admin@example.com"); err == nil {
		t.Error("mailboxExists() error = nil, want error for missing database")
	}
}

func TestMappingExists(t *testing.T) {
	aliases := "support@example.com admin@example.com\n" +
		"sales@example.com jane@example.com, admin@example.com\n"
	tests := []struct {
		name    string
		alias   string
		mailbox string
		want    bool
	}{
		{name: "direct", alias: "support@example.com", mailbox: "admin@example.com", want: true},
		{name: "second recipient", alias: "sales@example.com", mailbox: "admin@example.com", want: true},
		{name: "case insensitive", alias: "Support@Example.com", mailbox: "Admin@Example.com", want: true},
		{name: "wrong recipient", alias: "support@example.com", mailbox: "jane@example.com", want: false},
		{name: "unknown alias", alias: "ghost@example.com", mailbox: "admin@example.com", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDockerExec(t, "", aliases, false)
			got, err := mappingExists(tt.alias, tt.mailbox)
			if err != nil {
				t.Fatalf("mappingExists(%q, %q) error = %v", tt.alias, tt.mailbox, err)
			}
			if got != tt.want {
				t.Errorf("mappingExists(%q, %q) = %v, want %v", tt.alias, tt.mailbox, got, tt.want)
			}
		})
	}
}

func TestNormalizeEmail(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{in: "someone@external.example", want: "someone@external.example", ok: true},
		{in: "A.B@Sub.Example.com", want: "a.b@sub.example.com", ok: true},
		{in: "no-at-sign", ok: false},
		{in: "a@b@c", ok: false},
		{in: "x@.com", ok: false},
		{in: "x@", ok: false},
	}
	for _, tt := range tests {
		got, err := normalizeEmail(tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("normalizeEmail(%q) error = %v, want ok=%v", tt.in, err, tt.ok)
			continue
		}
		if err == nil && got != tt.want {
			t.Errorf("normalizeEmail(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestResolveMailbox(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	tests := []struct {
		in        string
		wantAddr  string
		wantLocal bool
		ok        bool
	}{
		{in: "admin", wantAddr: "admin@example.com", wantLocal: true, ok: true},
		{in: "Admin@Example.com", wantAddr: "admin@example.com", wantLocal: true, ok: true},
		{in: "someone@external.example", wantAddr: "someone@external.example", wantLocal: false, ok: true},
		{in: "someone@example.com", wantAddr: "someone@example.com", wantLocal: true, ok: true},
		{in: "Someone@EXAMPLE.com", wantAddr: "someone@example.com", wantLocal: true, ok: true},
		{in: "a@b@c", ok: false},
		{in: "bad space", ok: false},
		{in: "x@", ok: false},
		{in: "@x.com", ok: false},
		{in: "x@.com", ok: false},
	}
	for _, tt := range tests {
		addr, local, err := resolveMailbox(tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("resolveMailbox(%q) error = %v, want ok=%v", tt.in, err, tt.ok)
			continue
		}
		if err == nil && (addr != tt.wantAddr || local != tt.wantLocal) {
			t.Errorf("resolveMailbox(%q) = %q, local=%v; want %q, local=%v", tt.in, addr, local, tt.wantAddr, tt.wantLocal)
		}
	}
}

func TestMailboxArg(t *testing.T) {
	saved := cfg.defaultMailbox
	t.Cleanup(func() { cfg.defaultMailbox = saved })

	cfg.defaultMailbox = "admin@example.com"
	if got := mailboxArg([]string{"support", "jane@example.com"}); got != "jane@example.com" {
		t.Errorf("mailboxArg with explicit mailbox = %q, want %q", got, "jane@example.com")
	}
	if got := mailboxArg([]string{"support"}); got != "admin@example.com" {
		t.Errorf("mailboxArg without mailbox = %q, want default %q", got, "admin@example.com")
	}

	cfg.defaultMailbox = ""
	if got := mailboxArg([]string{"support"}); got != "" {
		t.Errorf("mailboxArg without default = %q, want empty", got)
	}
}

func TestListFilter(t *testing.T) {
	saved := cfg.defaultMailbox
	t.Cleanup(func() { cfg.defaultMailbox = saved })

	cfg.defaultMailbox = "admin@example.com"
	if got := listFilter(""); got != "admin@example.com" {
		t.Errorf("listFilter(\"\") = %q, want default %q", got, "admin@example.com")
	}
	if got := listFilter("*"); got != "" {
		t.Errorf("listFilter(\"*\") = %q, want empty (all)", got)
	}
	if got := listFilter("jane"); got != "jane" {
		t.Errorf("listFilter(\"jane\") = %q, want %q", got, "jane")
	}

	cfg.defaultMailbox = ""
	if got := listFilter(""); got != "" {
		t.Errorf("listFilter(\"\") without default = %q, want empty (all)", got)
	}
}

func TestLoadConfigDefaultMailbox(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })

	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("MAIL_CONTAINER", "mail")
	t.Setenv("MAIL_DOMAIN", "example.com")
	t.Setenv("BOT_USER_ID", "42")

	t.Setenv("DEFAULT_MAILBOX", "Admin@Example.com")
	if err := loadConfig(); err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.defaultMailbox != "admin@example.com" {
		t.Errorf("defaultMailbox = %q, want %q", cfg.defaultMailbox, "admin@example.com")
	}

	t.Setenv("DEFAULT_MAILBOX", "bad bad")
	if err := loadConfig(); err == nil {
		t.Error("loadConfig() error = nil, want error for invalid DEFAULT_MAILBOX")
	}
}

func TestNormalizeFilter(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{in: "admin", want: "admin", ok: true},
		{in: "someone@external.example", want: "someone@external.example", ok: true},
		{in: "Someone@EXTERNAL.example", want: "someone@external.example", ok: true},
		{in: "bad bad", ok: false},
		{in: "x@y@z", ok: false},
	}
	for _, tt := range tests {
		got, err := normalizeFilter(tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("normalizeFilter(%q) error = %v, want ok=%v", tt.in, err, tt.ok)
			continue
		}
		if err == nil && got != tt.want {
			t.Errorf("normalizeFilter(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRedactingWriter(t *testing.T) {
	const token = "123456789:test-secret"
	var buf bytes.Buffer
	w := redactingWriter{out: &buf, secrets: []string{token}}
	msg := []byte(`Post "https://api.telegram.org/bot123456789:test-secret/getUpdates": connection reset`)
	n, err := w.Write(msg)
	if err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if n != len(msg) {
		t.Errorf("Write() = %d, want %d", n, len(msg))
	}
	got := buf.String()
	if strings.Contains(got, token) {
		t.Errorf("log output = %q, contains token", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Errorf("log output = %q, missing redaction marker", got)
	}
}

func TestFilterAliasesFullAddress(t *testing.T) {
	aliases := []alias{
		{address: "a@example.com", recipients: []string{"someone@external.example"}},
		{address: "b@example.com", recipients: []string{"someone@external.example", "admin@example.com"}},
		{address: "c@example.com", recipients: []string{"other@outlook.com"}},
	}
	got := filterAliases(aliases, "someone@external.example")
	want := []alias{aliases[0], aliases[1]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("filterAliases() = %#v, want %#v", got, want)
	}
}
