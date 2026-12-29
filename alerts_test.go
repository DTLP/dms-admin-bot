package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestNormalizeConfig(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	conf := botConfig{Alerting: alertingConfig{
		Allow: []string{"203.0.113.10", "192.0.2.0/24", "203.0.113.10/32"},
		Mailboxes: map[string]*mailboxAlertConfig{
			"Admin": {
				Allow: []string{"10.0.0.0/8", "10.0.0.1"},
			},
			"paused@example.com": {Disabled: true},
			"sales@example.com":  nil,
		},
	}}
	if err := normalizeConfig(&conf); err != nil {
		t.Fatalf("normalizeConfig() error = %v", err)
	}
	a := conf.Alerting
	if a.PollSeconds != fallbackPollSeconds {
		t.Errorf("PollSeconds = %d, want %d", a.PollSeconds, fallbackPollSeconds)
	}
	wantAllow := []string{"192.0.2.0/24", "203.0.113.10/32"}
	if !reflect.DeepEqual(a.Allow, wantAllow) {
		t.Errorf("global Allow = %#v, want %#v", a.Allow, wantAllow)
	}
	admin := a.Mailboxes["admin@example.com"]
	if admin == nil || admin.Disabled {
		t.Fatalf("admin mailbox = %#v, want enabled", admin)
	}
	wantMailboxAllow := []string{"10.0.0.0/8"}
	if !reflect.DeepEqual(admin.Allow, wantMailboxAllow) {
		t.Errorf("admin Allow = %#v, want %#v", admin.Allow, wantMailboxAllow)
	}
	if paused := a.Mailboxes["paused@example.com"]; paused == nil || !paused.Disabled {
		t.Errorf("paused mailbox = %#v, want disabled", paused)
	}
	if sales := a.Mailboxes["sales@example.com"]; sales == nil || sales.Disabled {
		t.Errorf("sales mailbox = %#v, want present and enabled", sales)
	}

	conf = botConfig{Alerting: alertingConfig{Allow: []string{"0.0.0.0/0"}, Mailboxes: map[string]*mailboxAlertConfig{}}}
	if err := normalizeConfig(&conf); err == nil {
		t.Error("normalizeConfig() error = nil for /0, want error")
	}

	conf = botConfig{Alerting: alertingConfig{PollSeconds: 5, Mailboxes: map[string]*mailboxAlertConfig{}}}
	if err := normalizeConfig(&conf); err == nil {
		t.Error("normalizeConfig() error = nil for poll_seconds=5, want error")
	}
}

func TestAllowedLocked(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	store := &alertStore{config: botConfig{Alerting: alertingConfig{
		Allow: []string{"203.0.113.10/32", "192.0.2.0/24"},
		Mailboxes: map[string]*mailboxAlertConfig{
			"admin@example.com": {Allow: []string{"10.0.0.0/8"}},
		},
	}}}

	tests := []struct {
		name    string
		mailbox string
		ip      string
		want    bool
	}{
		{name: "global address", mailbox: "admin@example.com", ip: "203.0.113.10", want: true},
		{name: "global range", mailbox: "sales@example.com", ip: "192.0.2.55", want: true},
		{name: "mailbox range", mailbox: "admin@example.com", ip: "10.1.2.3", want: true},
		{name: "mailbox range other mailbox", mailbox: "sales@example.com", ip: "10.1.2.3", want: false},
		{name: "not allowed", mailbox: "admin@example.com", ip: "203.0.113.99", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := store.allowedLocked(tt.mailbox, tt.ip); got != tt.want {
				t.Errorf("allowedLocked(%q, %q) = %v, want %v", tt.mailbox, tt.ip, got, tt.want)
			}
		})
	}
}

func TestCollectNewEvents(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	now := time.Now().UTC()
	store := &alertStore{
		config: botConfig{Alerting: alertingConfig{
			Allow: []string{"192.0.2.0/24"},
			Mailboxes: map[string]*mailboxAlertConfig{
				"admin@example.com": {Allow: []string{"10.0.0.0/8"}},
				"off@example.com":   {Disabled: true},
			},
		}},
		state: alertState{Seen: map[string]map[string]time.Time{
			"admin@example.com": {"198.51.100.7": now},
		}},
	}

	events := []loginEvent{
		{User: "admin@example.com", IP: "192.0.2.10"},   // global allow
		{User: "admin@example.com", IP: "10.1.2.3"},     // mailbox allow
		{User: "admin@example.com", IP: "198.51.100.7"}, // seen
		{User: "admin@example.com", IP: "203.0.113.9"},  // new
		{User: "admin@example.com", IP: "203.0.113.9"},  // duplicate in same batch
		{User: "off@example.com", IP: "203.0.113.10"},   // disabled
		{User: "unconfigured@example.com", IP: "203.0.113.11"},
	}

	pending := store.collectNewEvents(events, now)
	admin := pending[alertKey{mailbox: "admin@example.com", ip: "203.0.113.9"}]
	if admin == nil {
		t.Fatal("pending alert for admin = nil")
	}
	if admin.mailbox != "admin@example.com" || admin.ip != "203.0.113.9" {
		t.Errorf("pending alert = %#v", admin)
	}
	if len(admin.events) != 1 {
		t.Errorf("admin events = %d, want 1", len(admin.events))
	}
	for key := range pending {
		if key.mailbox != "admin@example.com" || key.ip != "203.0.113.9" {
			t.Errorf("unexpected pending alert %#v", key)
		}
	}

	seen := store.state.Seen["admin@example.com"]
	if _, ok := seen["192.0.2.10"]; ok {
		t.Error("globally allowed IP was added to seen")
	}
	if _, ok := seen["10.1.2.3"]; ok {
		t.Error("mailbox-allowed IP was added to seen")
	}
	if _, ok := seen["203.0.113.9"]; !ok {
		t.Error("new IP was not added to seen")
	}
}

func TestSuppressRuleMatches(t *testing.T) {
	rule := suppressRule{Client: "Example Mail 1.2.3", Network: "Example Network"}
	tests := []struct {
		name    string
		client  string
		network string
		want    bool
	}{
		{"both match", "Example Mail 1.2.3", "Example Network (GB)", true},
		{"case insensitive", "example mail 1.2.3", "example network (gb)", true},
		{"client only", "Example Mail 1.2.3", "Example ISP (GB)", false},
		{"network only", "Other Mail", "Example Network (GB)", false},
		{"new client version", "Example Mail 1.3.0", "Example Network (GB)", false},
		{"empty client", "", "Example Network (GB)", false},
		{"empty network", "Example Mail 1.2.3", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rule.matches(tt.client, tt.network); got != tt.want {
				t.Errorf("matches(%q, %q) = %v, want %v", tt.client, tt.network, got, tt.want)
			}
		})
	}

	if (suppressRule{Client: "x"}).matches("x", "x") {
		t.Error("rule with no network matched")
	}
	if (suppressRule{Network: "x"}).matches("x", "x") {
		t.Error("rule with no client matched")
	}
}

func TestSuppressMatchLocked(t *testing.T) {
	store := &alertStore{config: botConfig{Alerting: alertingConfig{
		Suppress: []suppressRule{
			{Client: "Other Mail", Network: "Other ISP"},
			{Client: "Example Mail 1.2.3", Network: "Example Network"},
		},
	}}}

	rule, ok := store.suppressMatchLocked([]loginEvent{
		{Client: "Example Mail 1.2.3", Network: "Example Network (GB)"},
	})
	if !ok || rule.Client != "Example Mail 1.2.3" {
		t.Fatalf("suppressMatchLocked() = %#v, %v; want Example Mail rule", rule, ok)
	}

	if _, ok := store.suppressMatchLocked([]loginEvent{
		{Client: "Other Mail", Network: "Example Network (GB)"},
	}); ok {
		t.Error("alert suppressed on network alone")
	}
	if _, ok := store.suppressMatchLocked([]loginEvent{
		{Client: "Example Mail 1.2.3", Network: ""},
	}); ok {
		t.Error("alert suppressed when RDAP returned no network")
	}
}

func TestNormalizeConfigSuppress(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	conf := botConfig{Alerting: alertingConfig{
		Suppress:  []suppressRule{{Client: " Example Mail 1.2.3 ", Network: " Example Network "}},
		Mailboxes: map[string]*mailboxAlertConfig{},
	}}
	if err := normalizeConfig(&conf); err != nil {
		t.Fatalf("normalizeConfig() error = %v", err)
	}
	want := suppressRule{Client: "Example Mail 1.2.3", Network: "Example Network"}
	if got := conf.Alerting.Suppress[0]; got != want {
		t.Errorf("Suppress[0] = %#v, want %#v", got, want)
	}

	for _, rule := range []suppressRule{{Client: "x"}, {Network: "x"}, {}} {
		conf := botConfig{Alerting: alertingConfig{
			Suppress:  []suppressRule{rule},
			Mailboxes: map[string]*mailboxAlertConfig{},
		}}
		if err := normalizeConfig(&conf); err == nil {
			t.Errorf("normalizeConfig() error = nil for rule %#v, want error", rule)
		}
	}
}

func TestForgetSeenLocked(t *testing.T) {
	now := time.Now()
	store := &alertStore{state: alertState{Seen: map[string]map[string]time.Time{
		"admin@example.com": {
			"192.0.2.10": now,
			"192.0.2.11": now,
		},
		"dmitry@example.com": {
			"192.0.2.10": now,
		},
	}}}

	store.forgetSeenLocked([]string{"192.0.2.10"})
	if _, ok := store.state.Seen["admin@example.com"]["192.0.2.10"]; ok {
		t.Error("banned IP still in admin seen")
	}
	if _, ok := store.state.Seen["dmitry@example.com"]; ok {
		t.Error("empty dmitry seen map was not removed")
	}
	if _, ok := store.state.Seen["admin@example.com"]["192.0.2.11"]; !ok {
		t.Error("unrelated address was removed from admin seen")
	}
}

func TestPruneSeenAllowedLocked(t *testing.T) {
	store := &alertStore{
		config: botConfig{Alerting: alertingConfig{
			Allow: []string{"203.0.113.10/32"},
			Mailboxes: map[string]*mailboxAlertConfig{
				"admin@example.com": {Allow: []string{"10.0.0.0/8"}},
			},
		}},
		state: alertState{Seen: map[string]map[string]time.Time{
			"admin@example.com": {
				"203.0.113.10": time.Now(),
				"10.1.2.3":     time.Now(),
				"203.0.113.9":  time.Now(),
			},
		}},
	}
	store.pruneSeenAllowedLocked()
	seen := store.state.Seen["admin@example.com"]
	if _, ok := seen["203.0.113.10"]; ok {
		t.Error("globally allowed IP still in seen")
	}
	if _, ok := seen["10.1.2.3"]; ok {
		t.Error("mailbox-allowed IP still in seen")
	}
	if _, ok := seen["203.0.113.9"]; !ok {
		t.Error("unallowed IP was removed from seen")
	}
}

func TestParseLoginEvents(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	lines := []string{
		`2026-12-07T15:31:04.123456789Z 2026-12-07T15:31:04.123456789Z mail dovecot: imap-login: Logged in: user=<Admin@Example.com>, method=PLAIN, rip=192.0.2.10, lip=10.0.0.1`,
		`2026-12-07T15:31:05.123456789Z 2026-12-07T15:31:05.123456789Z mail dovecot: pop3-login: Logged in: user=<jane@example.com>, method=PLAIN, rip=192.0.2.11, lip=10.0.0.1`,
		`2026-12-07T15:31:06.123456789Z 2026-12-07T15:31:06.123456789Z mail postfix/submissions/smtpd[1]: warning: SASL authentication successful; sasl_method=PLAIN, sasl_username=admin@example.com, client=unknown[192.0.2.12], user=<admin@example.com>`,
		`2026-12-07T15:31:07.123456789Z 2026-12-07T15:31:07.123456789Z mail dovecot: imap-login: Disconnected (no auth attempts)`,
	}

	events := parseLoginEvents(lines)
	if len(events) != 3 {
		t.Fatalf("parseLoginEvents() returned %d events, want 3", len(events))
	}
	want := []struct {
		ip   string
		kind string
		user string
	}{
		{ip: "192.0.2.10", kind: "imap", user: "admin@example.com"},
		{ip: "192.0.2.11", kind: "pop3", user: "jane@example.com"},
		{ip: "192.0.2.12", kind: "smtp", user: "admin@example.com"},
	}
	for i, wantEvent := range want {
		if events[i].IP != wantEvent.ip || events[i].Kind != wantEvent.kind || events[i].User != wantEvent.user {
			t.Errorf("event %d = %#v, want ip=%s kind=%s user=%s", i, events[i], wantEvent.ip, wantEvent.kind, wantEvent.user)
		}
	}
}

func TestParseIDEvents(t *testing.T) {
	line := `2026-12-07T15:31:04.123456789Z 2026-12-07T15:31:04.123456789Z mail dovecot: imap-login: {"event":"imap_id_received","fields":{"remote_ip":"192.0.2.10","id_param_name":"Thunderbird","id_param_version":"128.0","id_param_os":"Linux"}}`
	clients := parseIDEvents([]string{line})
	if got, want := clients["192.0.2.10"], "Thunderbird 128.0 (Linux)"; got != want {
		t.Errorf("clients[192.0.2.10] = %q, want %q", got, want)
	}
}

func TestPollWaitsForClientIDBeforeActions(t *testing.T) {
	savedDomain := cfg.mailDomain
	savedLogs := dockerLogs
	savedRDAP := rdapLookup
	savedSleep := alertSleep
	t.Cleanup(func() {
		cfg.mailDomain = savedDomain
		dockerLogs = savedLogs
		rdapLookup = savedRDAP
		alertSleep = savedSleep
	})
	cfg.mailDomain = "example.com"

	now := time.Now().UTC()
	loginTime := now.Add(-100 * time.Millisecond)
	loginLine := fmt.Sprintf("%s %s mail dovecot: imap-login: Logged in: user=<admin@example.com>, method=PLAIN, rip=192.0.2.10, lip=10.0.0.1",
		loginTime.Format(time.RFC3339Nano), loginTime.Format(time.RFC3339Nano))
	idLine := fmt.Sprintf("%s %s mail dovecot: imap-login: {\"event\":\"imap_id_received\",\"fields\":{\"remote_ip\":\"192.0.2.10\",\"id_param_name\":\"Thunderbird for Android\",\"id_param_version\":\"26.1\"}}",
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))

	calls := 0
	dockerLogs = func(time.Time) (string, error) {
		calls++
		if calls == 1 {
			return loginLine, nil
		}
		return loginLine + "\n" + idLine, nil
	}
	rdapLookup = func(string) string { return "O2Online (GB)" }
	var sleeps []time.Duration
	alertSleep = func(d time.Duration) {
		sleeps = append(sleeps, d)
	}

	conf := botConfig{Alerting: alertingConfig{
		PollSeconds: 60,
		Suppress:    []suppressRule{{Client: "Thunderbird for Android", Network: "O2Online"}},
		Mailboxes:   map[string]*mailboxAlertConfig{"admin@example.com": {}},
	}}
	dir := t.TempDir()
	configData, err := json.Marshal(conf)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, configData, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store := &alertStore{
		configPath: configPath,
		statePath:  filepath.Join(dir, "state.json"),
		config:     conf,
		state: alertState{
			Seen:      map[string]map[string]time.Time{},
			Alerts:    map[string]*loginAlert{},
			LastCheck: now.Add(-time.Minute),
		},
	}

	if err := store.poll(nil); err != nil {
		t.Fatalf("poll() error = %v", err)
	}
	if len(sleeps) != 1 {
		t.Fatalf("sleeps = %v, want one client grace wait", sleeps)
	}
	if sleeps[0] <= 0 || sleeps[0] > alertClientGrace {
		t.Errorf("sleep = %v, want between 0 and %v", sleeps[0], alertClientGrace)
	}
	if calls != 2 {
		t.Errorf("dockerLogs calls = %d, want 2", calls)
	}
	if len(store.state.Alerts) != 0 {
		t.Errorf("alerts = %d, want 0 after suppress rule matched", len(store.state.Alerts))
	}
	if _, ok := store.state.Seen["admin@example.com"]["192.0.2.10"]; ok {
		t.Error("suppressed address was left in seen")
	}
}

func callbackData(button tgbotapi.InlineKeyboardButton) string {
	if button.CallbackData == nil {
		return ""
	}
	return *button.CallbackData
}

func TestBuildAlertKeyboard(t *testing.T) {
	a := &loginAlert{
		ID:      "abc123",
		Mailbox: "admin@example.com",
		IPs:     []string{"192.0.2.10", "192.0.2.11"},
		Allowed: []string{"192.0.2.10"},
		Status:  "pending",
	}
	kb := buildAlertKeyboard(a)
	if len(kb.InlineKeyboard) != 2 {
		t.Fatalf("keyboard rows = %d, want 2 (lock, acknowledge)", len(kb.InlineKeyboard))
	}
	if got := callbackData(kb.InlineKeyboard[0][0]); got != "a|abc123|lock" {
		t.Errorf("lock callback = %q", got)
	}
	if got := callbackData(kb.InlineKeyboard[1][0]); got != "a|abc123|ack" {
		t.Errorf("ack callback = %q", got)
	}

	a.Status = "acknowledged"
	kb = buildAlertKeyboard(a)
	if kb.InlineKeyboard == nil {
		t.Error("acknowledged keyboard is nil; Telegram requires an empty array")
	}
	if len(kb.InlineKeyboard) != 0 {
		t.Errorf("acknowledged keyboard rows = %d, want 0", len(kb.InlineKeyboard))
	}
	data, err := json.Marshal(kb)
	if err != nil {
		t.Fatalf("marshal acknowledged keyboard: %v", err)
	}
	if got, want := string(data), `{"inline_keyboard":[]}`; got != want {
		t.Errorf("acknowledged keyboard JSON = %s, want %s", got, want)
	}
}

func TestAuditFormat(t *testing.T) {
	var buf bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(saved) })

	audit(42, "mailbox=%s ip=%s", "admin@example.com", "192.0.2.10")
	got := buf.String()
	want := "audit user=42 mailbox=admin@example.com ip=192.0.2.10"
	if !strings.Contains(got, want) {
		t.Errorf("audit log = %q, want it to contain %q", got, want)
	}
	if strings.Contains(got, "MISSING") {
		t.Errorf("audit log = %q, contains a formatting error", got)
	}
}

func TestBuildConfirmKeyboardAndText(t *testing.T) {
	a := &loginAlert{
		ID:      "abc123",
		Mailbox: "admin@example.com",
		IPs:     []string{"192.0.2.10"},
		Status:  "pending",
	}

	kb := buildConfirmKeyboard(a, "lock")
	if len(kb.InlineKeyboard) != 1 || len(kb.InlineKeyboard[0]) != 2 {
		t.Fatalf("lock confirmation keyboard = %#v", kb.InlineKeyboard)
	}
	if got := callbackData(kb.InlineKeyboard[0][0]); got != "a|abc123|lock_yes" {
		t.Errorf("lock confirm callback = %q", got)
	}
	if got := callbackData(kb.InlineKeyboard[0][1]); got != "a|abc123|lock_no" {
		t.Errorf("lock cancel callback = %q", got)
	}
	text := buildConfirmText(a, "lock")
	for _, want := range []string{"192.0.2.10", "rotate", "logged out"} {
		if !strings.Contains(text, want) {
			t.Errorf("lock confirmation = %q, missing %q", text, want)
		}
	}

	kb = buildConfirmKeyboard(a, "ack")
	if got := callbackData(kb.InlineKeyboard[0][0]); got != "a|abc123|ack_yes" {
		t.Errorf("ack confirm callback = %q", got)
	}
	if got := callbackData(kb.InlineKeyboard[0][1]); got != "a|abc123|ack_no" {
		t.Errorf("ack cancel callback = %q", got)
	}
	text = buildConfirmText(a, "ack")
	if !strings.Contains(text, "allowlist") {
		t.Errorf("ack confirmation = %q, missing allowlist note", text)
	}
}

func TestBuildAlertText(t *testing.T) {
	a := &loginAlert{
		Mailbox: "admin@example.com",
		IPs:     []string{"192.0.2.10"},
		Events: []loginEvent{{
			IP:      "192.0.2.10",
			Kind:    "imap",
			Client:  "Thunderbird",
			Network: "Example Net (DE)",
			Time:    time.Date(2026, 12, 7, 15, 31, 0, 0, time.UTC),
		}},
		Status: "pending",
	}
	text := buildAlertText(a)
	for _, want := range []string{"admin@example.com", "192.0.2.10", "Example Net (DE)", "Thunderbird", "Locking bans this address", "IMAP/POP3"} {
		if !strings.Contains(text, want) {
			t.Errorf("buildAlertText() = %q, missing %q", text, want)
		}
	}
	if strings.Contains(text, "all addresses") {
		t.Errorf("buildAlertText() = %q, still says all addresses", text)
	}

	a.Status = "acknowledged"
	text = buildAlertText(a)
	if !strings.Contains(text, "not added to the allowlist") {
		t.Errorf("acknowledged text = %q, missing allowlist note", text)
	}
}

func TestPublicAlertIP(t *testing.T) {
	for _, ip := range []string{"192.0.2.10", "198.51.100.10", "203.0.113.10", "2001:db8::1"} {
		if _, err := publicAlertIP(ip); err != nil {
			t.Errorf("publicAlertIP(%q) error = %v, want nil", ip, err)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.1.1", "100.64.0.1", "198.18.0.1", "240.0.0.1", "fe80::1", "not-an-ip"} {
		if _, err := publicAlertIP(ip); err == nil {
			t.Errorf("publicAlertIP(%q) error = nil, want error", ip)
		}
	}
}

func TestParseAlertPrefix(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{in: "203.0.113.10", want: "203.0.113.10/32", ok: true},
		{in: "192.0.2.0/24", want: "192.0.2.0/24", ok: true},
		{in: "192.0.2.55/24", want: "192.0.2.0/24", ok: true},
		{in: "2001:db8::1", want: "2001:db8::1/128", ok: true},
		{in: "nonsense", ok: false},
	}
	for _, tt := range tests {
		got, err := parseAlertPrefix(tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("parseAlertPrefix(%q) error = %v, want ok=%v", tt.in, err, tt.ok)
			continue
		}
		if err == nil && got.String() != tt.want {
			t.Errorf("parseAlertPrefix(%q) = %q, want %q", tt.in, got.String(), tt.want)
		}
	}
}

func TestGeneratePassword(t *testing.T) {
	password, err := generatePassword(alertPasswordLength)
	if err != nil {
		t.Fatalf("generatePassword() error = %v", err)
	}
	if len(password) != alertPasswordLength {
		t.Errorf("password length = %d, want %d", len(password), alertPasswordLength)
	}
	for _, r := range password {
		if !strings.ContainsRune(passwordAlphabet, r) {
			t.Errorf("password contains %q, not in alphabet", r)
		}
	}
	other, err := generatePassword(alertPasswordLength)
	if err != nil {
		t.Fatalf("generatePassword() error = %v", err)
	}
	if password == other {
		t.Error("two generated passwords are identical")
	}
}

func TestLockMailbox(t *testing.T) {
	savedExec := dockerExec
	savedInput := dockerExecInput
	savedAlerts := alerts
	t.Cleanup(func() {
		dockerExec = savedExec
		dockerExecInput = savedInput
		alerts = savedAlerts
	})

	alerts = &alertStore{config: botConfig{Alerting: alertingConfig{Mailboxes: map[string]*mailboxAlertConfig{}}}}
	var commands []string
	dockerExec = func(args ...string) (string, error) {
		command := strings.Join(args, " ")
		commands = append(commands, command)
		return "", nil
	}
	var input string
	dockerExecInput = func(in string, args ...string) (string, error) {
		input = in
		commands = append(commands, strings.Join(args, " "))
		return "", nil
	}

	a := &loginAlert{
		Mailbox: "admin@example.com",
		IPs:     []string{"192.0.2.10", "10.0.0.1"},
		Allowed: []string{},
	}
	result, password := lockMailbox(a)
	for _, want := range []string{"banned", "192.0.2.10", "not a public unicast address", "dropped IMAP/POP3 sessions", "rotated password"} {
		if !strings.Contains(result, want) {
			t.Errorf("lockMailbox() result = %q, missing %q", result, want)
		}
	}
	if len(password) != alertPasswordLength {
		t.Errorf("password length = %d, want %d", len(password), alertPasswordLength)
	}
	if got, want := input, password+"\n"+password+"\n"; got != want {
		t.Errorf("dockerExecInput input = %q, want %q", got, want)
	}
	joined := strings.Join(commands, "\n")
	for _, want := range []string{
		"setup fail2ban ban 192.0.2.10",
		"doveadm kick admin@example.com",
		"doveadm auth cache flush admin@example.com",
		"setup email update admin@example.com",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("commands = %q, missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "ban 10.0.0.1") {
		t.Error("lockMailbox tried to ban a private address")
	}
}

func TestRotateMailboxPassword(t *testing.T) {
	savedExec := dockerExec
	savedInput := dockerExecInput
	t.Cleanup(func() {
		dockerExec = savedExec
		dockerExecInput = savedInput
	})

	var commands []string
	dockerExec = func(args ...string) (string, error) {
		commands = append(commands, strings.Join(args, " "))
		return "", nil
	}
	var input string
	dockerExecInput = func(in string, args ...string) (string, error) {
		input = in
		commands = append(commands, strings.Join(args, " "))
		return "", nil
	}

	lines, password := rotateMailboxPassword("admin@example.com")
	if len(password) != alertPasswordLength {
		t.Errorf("password length = %d, want %d", len(password), alertPasswordLength)
	}
	if got, want := input, password+"\n"+password+"\n"; got != want {
		t.Errorf("dockerExecInput input = %q, want %q", got, want)
	}

	joined := strings.Join(lines, "\n") + "\n" + strings.Join(commands, "\n")
	for _, want := range []string{
		"dropped IMAP/POP3 sessions",
		"flushed auth cache",
		"rotated password",
		"doveadm kick admin@example.com",
		"doveadm auth cache flush admin@example.com",
		"setup email update admin@example.com",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("rotateMailboxPassword output = %q, missing %q", joined, want)
		}
	}
}

func TestResolveLocalMailbox(t *testing.T) {
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	fakeDockerExec(t, "admin@example.com|hash\n", "", false)

	got, err := resolveLocalMailbox("Admin")
	if err != nil {
		t.Fatalf("resolveLocalMailbox(Admin) error = %v", err)
	}
	if got != "admin@example.com" {
		t.Errorf("resolveLocalMailbox(Admin) = %q, want admin@example.com", got)
	}
	for _, arg := range []string{"ghost", "someone@external.example", "bad bad"} {
		if _, err := resolveLocalMailbox(arg); err == nil {
			t.Errorf("resolveLocalMailbox(%q) error = nil, want error", arg)
		}
	}
}

func TestNewAlertStore(t *testing.T) {
	dir := t.TempDir()
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	store, err := newAlertStore(dir)
	if err != nil {
		t.Fatalf("newAlertStore() error = %v", err)
	}
	if store.config.Alerting.PollSeconds != fallbackPollSeconds {
		t.Errorf("PollSeconds = %d, want %d", store.config.Alerting.PollSeconds, fallbackPollSeconds)
	}
	for _, name := range []string{"config.json", "state.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s missing: %v", name, err)
		}
	}
	if _, err := newAlertStore(dir); err != nil {
		t.Fatalf("reload newAlertStore() error = %v", err)
	}
}

func TestReloadConfig(t *testing.T) {
	dir := t.TempDir()
	saved := cfg.mailDomain
	cfg.mailDomain = "example.com"
	t.Cleanup(func() { cfg.mailDomain = saved })

	store, err := newAlertStore(dir)
	if err != nil {
		t.Fatalf("newAlertStore() error = %v", err)
	}
	conf := `{
  "alerting": {
    "poll_seconds": 30,
    "allow": ["203.0.113.10"],
    "mailboxes": {
      "admin": {"allow": ["10.0.0.0/8"]}
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(conf), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.reloadConfigLocked(); err != nil {
		t.Fatalf("reloadConfigLocked() error = %v", err)
	}
	if store.config.Alerting.PollSeconds != 30 {
		t.Errorf("PollSeconds = %d, want 30", store.config.Alerting.PollSeconds)
	}
	admin := store.config.Alerting.Mailboxes["admin@example.com"]
	if admin == nil || admin.Disabled {
		t.Fatalf("admin mailbox = %#v, want enabled", admin)
	}
	if got := fmt.Sprintf("%v", admin.Allow); got != "[10.0.0.0/8]" {
		t.Errorf("admin Allow = %s", got)
	}
}
