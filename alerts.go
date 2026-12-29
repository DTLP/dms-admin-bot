package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	alertLookback       = 24 * time.Hour
	alertLogOverlap     = 5 * time.Second
	alertClientGrace    = 5 * time.Second
	alertRetention      = 30 * 24 * time.Hour
	alertEventLimit     = 5
	alertPasswordLength = 32
	alertExecTimeout    = 30 * time.Second
	fallbackPollSeconds = 60
	minPollSeconds      = 10
	maxPollSeconds      = 3600
	maxSeenPerMailbox   = 10000
	seenRetention       = 180 * 24 * time.Hour
	passwordAlphabet    = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// alertStore keeps user configuration separate from bot state. config.json is
// safe to edit by hand; state.json is owned by the bot.
type alertStore struct {
	configPath string
	statePath  string
	mu         sync.Mutex
	config     botConfig
	state      alertState
	configMod  time.Time
	configSize int64
}

type botConfig struct {
	Alerting alertingConfig `json:"alerting"`
}

type alertingConfig struct {
	PollSeconds int                            `json:"poll_seconds"`
	Allow       []string                       `json:"allow,omitempty"`
	Suppress    []suppressRule                 `json:"suppress,omitempty"`
	Mailboxes   map[string]*mailboxAlertConfig `json:"mailboxes"`
}

type mailboxAlertConfig struct {
	Disabled bool     `json:"disabled,omitempty"`
	Allow    []string `json:"allow,omitempty"`
}

// suppressRule drops a login alert without sending it when the client and
// network both contain the given text, ignoring case. Both fields are
// required so a rule can never match on the network alone.
type suppressRule struct {
	Client  string `json:"client"`
	Network string `json:"network"`
}

func (r suppressRule) matches(client, network string) bool {
	if r.Client == "" || r.Network == "" {
		return false
	}
	return strings.Contains(strings.ToLower(client), strings.ToLower(r.Client)) &&
		strings.Contains(strings.ToLower(network), strings.ToLower(r.Network))
}

type alertState struct {
	Seen      map[string]map[string]time.Time `json:"seen,omitempty"`
	Alerts    map[string]*loginAlert          `json:"alerts"`
	LastCheck time.Time                       `json:"last_check"`
}

type loginAlert struct {
	ID        string       `json:"id"`
	Mailbox   string       `json:"mailbox"`
	ChatID    int64        `json:"chat_id"`
	MessageID int          `json:"message_id"`
	Created   time.Time    `json:"created"`
	Events    []loginEvent `json:"events"`
	IPs       []string     `json:"ips"`
	Allowed   []string     `json:"allowed,omitempty"`
	Status    string       `json:"status"`
	Result    string       `json:"result,omitempty"`
}

type loginEvent struct {
	Time    time.Time `json:"time"`
	IP      string    `json:"ip"`
	Kind    string    `json:"kind"`
	User    string    `json:"user"`
	Client  string    `json:"client,omitempty"`
	Network string    `json:"network,omitempty"`
}

type alertKey struct {
	mailbox string
	ip      string
}

type pendingAlert struct {
	mailbox string
	ip      string
	events  []loginEvent
}

var alerts *alertStore

// dockerLogs reads the mail container's logs since the given time. It is a
// variable so tests can replace it.
var dockerLogs = func(since time.Time) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), alertExecTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "docker", "logs",
		"--since", since.UTC().Format(time.RFC3339Nano),
		"--timestamps", cfg.mailContainer)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker logs: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// alertSleep waits for a missing IMAP client ID. It is a variable so tests can
// substitute a fake.
var alertSleep = time.Sleep

// dockerExecInput runs a command inside the mail container with stdin. It is
// separate from dockerExec so tests can inspect the input, and so passwords
// never appear in the process arguments.
var dockerExecInput = func(input string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
	defer cancel()

	cmdArgs := append([]string{"exec", "-i", cfg.mailContainer}, args...)
	cmd := exec.CommandContext(ctx, "docker", cmdArgs...)
	cmd.Stdin = strings.NewReader(input)

	out, err := cmd.CombinedOutput()
	return string(out), err
}

// rdapLookup returns a human-readable network description for an address, or
// an empty string when RDAP is unavailable. It is a variable for tests.
var rdapLookup = func(ip string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://rdap.org/ip/"+url.PathEscape(ip), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "dms-admin-bot")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var data struct {
		Name    string `json:"name"`
		Country string `json:"country"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return ""
	}

	name := truncate(strings.Join(strings.Fields(data.Name), " "), 60)
	country := strings.ToUpper(strings.TrimSpace(data.Country))
	switch {
	case name != "" && country != "":
		return name + " (" + country + ")"
	case name != "":
		return name
	default:
		return country
	}
}

// newAlertStore creates the state directory, a default config.json when one is
// missing, and loads both files. A fresh state starts at the current time so
// an install does not alert on historical logins.
func newAlertStore(dir string) (*alertStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	s := &alertStore{
		configPath: filepath.Join(dir, "config.json"),
		statePath:  filepath.Join(dir, "state.json"),
		config: botConfig{
			Alerting: alertingConfig{
				PollSeconds: fallbackPollSeconds,
				Mailboxes:   map[string]*mailboxAlertConfig{},
			},
		},
		state: alertState{
			Seen:   map[string]map[string]time.Time{},
			Alerts: map[string]*loginAlert{},
		},
	}

	data, err := os.ReadFile(s.configPath)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.config); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.configPath, err)
		}
		if err := normalizeConfig(&s.config); err != nil {
			return nil, fmt.Errorf("%s: %w", s.configPath, err)
		}
	case os.IsNotExist(err):
		if err := s.saveConfigLocked(); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}

	s.rememberConfigFileLocked()

	data, err = os.ReadFile(s.statePath)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.state); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.statePath, err)
		}
	case os.IsNotExist(err):
		s.state.LastCheck = time.Now().UTC()
	default:
		return nil, err
	}

	if s.state.Seen == nil {
		s.state.Seen = map[string]map[string]time.Time{}
	}
	if s.state.Alerts == nil {
		s.state.Alerts = map[string]*loginAlert{}
	}
	if s.state.LastCheck.IsZero() {
		s.state.LastCheck = time.Now().UTC()
	}
	s.pruneSeenAllowedLocked()
	if err := s.saveStateLocked(); err != nil {
		return nil, err
	}

	return s, nil
}

func normalizeConfig(c *botConfig) error {
	a := &c.Alerting

	if a.PollSeconds == 0 {
		a.PollSeconds = fallbackPollSeconds
	}
	if a.PollSeconds < minPollSeconds || a.PollSeconds > maxPollSeconds {
		return fmt.Errorf("alerting.poll_seconds must be between %d and %d", minPollSeconds, maxPollSeconds)
	}
	if a.Mailboxes == nil {
		a.Mailboxes = map[string]*mailboxAlertConfig{}
	}

	var err error
	if a.Allow, err = normalizeAllow(a.Allow); err != nil {
		return fmt.Errorf("alerting.allow: %w", err)
	}

	for i := range a.Suppress {
		rule := &a.Suppress[i]
		rule.Client = strings.TrimSpace(rule.Client)
		rule.Network = strings.TrimSpace(rule.Network)
		if rule.Client == "" || rule.Network == "" {
			return fmt.Errorf("alerting.suppress: rule %d needs both client and network", i+1)
		}
	}

	normalized := make(map[string]*mailboxAlertConfig, len(a.Mailboxes))
	for rawAddr, mc := range a.Mailboxes {
		addr := strings.ToLower(strings.TrimSpace(rawAddr))
		if addr == "" {
			return fmt.Errorf("empty mailbox address")
		}
		if !strings.Contains(addr, "@") {
			addr += "@" + strings.ToLower(cfg.mailDomain)
		}
		if mc == nil {
			mc = &mailboxAlertConfig{}
		}
		if mc.Allow, err = normalizeAllow(mc.Allow); err != nil {
			return fmt.Errorf("mailbox %s: %w", addr, err)
		}
		normalized[addr] = mc
	}
	a.Mailboxes = normalized

	return nil
}

func normalizeAllow(raw []string) ([]string, error) {
	var prefixes []netip.Prefix
	for _, item := range raw {
		prefix, err := parseAlertPrefix(item)
		if err != nil {
			return nil, err
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("refusing a /0 range")
		}
		prefixes = append(prefixes, prefix)
	}

	// Broader ranges first, so redundant narrower entries are dropped.
	sort.Slice(prefixes, func(i, j int) bool {
		if prefixes[i].Bits() != prefixes[j].Bits() {
			return prefixes[i].Bits() < prefixes[j].Bits()
		}
		return prefixes[i].String() < prefixes[j].String()
	})

	var allow []string
	for _, prefix := range prefixes {
		covered := false
		for _, existing := range allow {
			existingPrefix, err := netip.ParsePrefix(existing)
			if err == nil && existingPrefix.Bits() <= prefix.Bits() && existingPrefix.Contains(prefix.Addr()) {
				covered = true
				break
			}
		}
		if !covered {
			allow = append(allow, prefix.String())
		}
	}
	sort.Strings(allow)
	return allow, nil
}

func (s *alertStore) saveConfigLocked() error {
	return writeJSONAtomic(s.configPath, s.config)
}

func (s *alertStore) saveStateLocked() error {
	s.pruneStateLocked(time.Now().UTC())
	return writeJSONAtomic(s.statePath, s.state)
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// reloadConfigLocked applies config.json edits without restarting the bot. A
// parse error keeps the previous configuration in force.
func (s *alertStore) reloadConfigLocked() error {
	data, err := os.ReadFile(s.configPath)
	if err != nil {
		return err
	}

	var next botConfig
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	if err := normalizeConfig(&next); err != nil {
		return err
	}
	s.config = next
	s.pruneSeenAllowedLocked()
	s.rememberConfigFileLocked()
	return nil
}

func (s *alertStore) rememberConfigFileLocked() {
	info, err := os.Stat(s.configPath)
	if err != nil {
		return
	}
	s.configMod = info.ModTime()
	s.configSize = info.Size()
}

// configChanged reports whether config.json changed since the last load. The
// poll loop checks it while waiting so edits apply without a restart, even
// when the configured interval is long.
func (s *alertStore) configChanged() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	info, err := os.Stat(s.configPath)
	if err != nil {
		return false
	}
	if info.ModTime().Equal(s.configMod) && info.Size() == s.configSize {
		return false
	}
	s.configMod = info.ModTime()
	s.configSize = info.Size()
	return true
}

func (s *alertStore) pruneStateLocked(now time.Time) {
	for mailbox, seen := range s.state.Seen {
		for ip, when := range seen {
			if now.Sub(when) > seenRetention {
				delete(seen, ip)
			}
		}
		if len(seen) > maxSeenPerMailbox {
			type entry struct {
				ip   string
				when time.Time
			}
			entries := make([]entry, 0, len(seen))
			for ip, when := range seen {
				entries = append(entries, entry{ip: ip, when: when})
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].when.Before(entries[j].when) })
			for _, e := range entries[:len(entries)-maxSeenPerMailbox] {
				delete(seen, e.ip)
			}
		}
		if len(seen) == 0 {
			delete(s.state.Seen, mailbox)
		}
	}
	for id, a := range s.state.Alerts {
		if now.Sub(a.Created) > alertRetention {
			delete(s.state.Alerts, id)
		}
	}
}

func (s *alertStore) seenLocked(addr string) map[string]time.Time {
	addr = strings.ToLower(addr)
	seen := s.state.Seen[addr]
	if seen == nil {
		seen = map[string]time.Time{}
		s.state.Seen[addr] = seen
	}
	return seen
}

func (s *alertStore) allowedLocked(addr, ip string) bool {
	addrIP, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	if prefixListContains(s.config.Alerting.Allow, addrIP) {
		return true
	}
	mc := s.config.Alerting.Mailboxes[strings.ToLower(addr)]
	if mc == nil {
		return false
	}
	return prefixListContains(mc.Allow, addrIP)
}

func prefixListContains(allow []string, addr netip.Addr) bool {
	for _, raw := range allow {
		prefix, err := netip.ParsePrefix(raw)
		if err == nil && prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// pruneSeenAllowedLocked drops seen entries that are now explicitly allowed.
// This keeps the two concepts separate: un-allowing an address makes the next
// login alert again instead of staying quiet for the rest of the seen window.
func (s *alertStore) pruneSeenAllowedLocked() {
	for mailbox, seen := range s.state.Seen {
		for ip := range seen {
			if s.allowedLocked(mailbox, ip) {
				delete(seen, ip)
			}
		}
		if len(seen) == 0 {
			delete(s.state.Seen, mailbox)
		}
	}
}

// forgetSeenLocked removes banned addresses from seen for every mailbox. The
// fail2ban ban is global, so a later unban should make any mailbox alert again
// instead of staying quiet for the rest of the seen window.
func (s *alertStore) forgetSeenLocked(ips []string) {
	for mailbox, seen := range s.state.Seen {
		for _, ip := range ips {
			delete(seen, ip)
		}
		if len(seen) == 0 {
			delete(s.state.Seen, mailbox)
		}
	}
}

func (s *alertStore) pollLoop(bot *tgbotapi.BotAPI) {
	// Give the update loop a moment to start and avoid racing with startup.
	time.Sleep(5 * time.Second)
	for {
		if err := s.poll(bot); err != nil {
			log.Printf("alerts: %v", err)
		}

		deadline := time.Now().Add(s.interval())
		for time.Now().Before(deadline) {
			time.Sleep(time.Second)
			if s.configChanged() {
				break
			}
		}
	}
}

func (s *alertStore) interval() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	seconds := s.config.Alerting.PollSeconds
	if seconds < minPollSeconds {
		seconds = minPollSeconds
	}
	if seconds > maxPollSeconds {
		seconds = maxPollSeconds
	}
	return time.Duration(seconds) * time.Second
}

func (s *alertStore) poll(bot *tgbotapi.BotAPI) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Pick up edits to config.json on every cycle.
	if err := s.reloadConfigLocked(); err != nil {
		log.Printf("alerts: reload config: %v", err)
	}

	now := time.Now().UTC()
	since := s.state.LastCheck
	if since.IsZero() || now.Sub(since) > alertLookback {
		since = now.Add(-alertLookback)
	}

	out, err := dockerLogs(since)
	if err != nil {
		return err
	}

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}

	events := parseLoginEvents(lines)
	clients := parseIDEvents(lines)
	pending := s.collectNewEvents(events, now)

	if len(pending) == 0 {
		s.state.LastCheck = now.Add(-alertLogOverlap)
		return s.saveStateLocked()
	}

	if wait := clientGraceWait(pending, clients, now); wait > 0 {
		alertSleep(wait)
		out, err := dockerLogs(since)
		if err != nil {
			log.Printf("alerts: reload logs for client ID: %v", err)
		} else {
			lines = strings.Split(strings.TrimRight(out, "\n"), "\n")
			if len(lines) == 1 && lines[0] == "" {
				lines = nil
			}
			for ip, client := range parseIDEvents(lines) {
				clients[ip] = client
			}
		}
	}

	keys := make([]alertKey, 0, len(pending))
	for key := range pending {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].mailbox != keys[j].mailbox {
			return keys[i].mailbox < keys[j].mailbox
		}
		return keys[i].ip < keys[j].ip
	})

	networks := map[string]string{}
	failed := false
	for _, key := range keys {
		p := pending[key]
		for i := range p.events {
			if client, ok := clients[p.ip]; ok {
				p.events[i].Client = client
			}
			network, ok := networks[p.ip]
			if !ok {
				network = rdapLookup(p.ip)
				networks[p.ip] = network
			}
			p.events[i].Network = network
		}

		if rule, ok := s.suppressMatchLocked(p.events); ok {
			// Do not mark it seen: the login stays unacknowledged, so it
			// alerts again if the rule stops matching or is removed.
			delete(s.state.Seen[p.mailbox], p.ip)
			log.Printf("suppressed login alert for %s from %s: client %q on %q matches rule client %q network %q",
				p.mailbox, p.ip, p.events[0].Client, p.events[0].Network, rule.Client, rule.Network)
			continue
		}

		id, err := newAlertID()
		if err != nil {
			return err
		}
		a := &loginAlert{
			ID:      id,
			Mailbox: p.mailbox,
			ChatID:  cfg.alertChatID,
			Created: now,
			Events:  p.events,
			IPs:     []string{p.ip},
			Status:  "pending",
		}

		msg := tgbotapi.NewMessage(a.ChatID, buildAlertText(a))
		msg.ParseMode = "HTML"
		msg.ReplyMarkup = buildAlertKeyboard(a)
		sent, err := bot.Send(msg)
		if err != nil {
			log.Printf("send alert for %s from %s: %v", p.mailbox, p.ip, err)
			delete(s.state.Seen[p.mailbox], p.ip)
			failed = true
			continue
		}

		a.MessageID = sent.MessageID
		s.state.Alerts[a.ID] = a
		log.Printf("sent login alert %s for %s from %s", a.ID, p.mailbox, p.ip)
	}

	if !failed {
		s.state.LastCheck = now.Add(-alertLogOverlap)
	}
	return s.saveStateLocked()
}

// clientGraceWait returns how long to wait for a client ID event that follows
// a login. Dovecot logs the login first and the IMAP ID command separately, so
// a poll that lands between them would otherwise miss the client and bypass a
// suppress rule.
func clientGraceWait(pending map[alertKey]*pendingAlert, clients map[string]string, now time.Time) time.Duration {
	var wait time.Duration
	for _, p := range pending {
		if _, ok := clients[p.ip]; ok {
			continue
		}
		for _, event := range p.events {
			remaining := alertClientGrace - now.Sub(event.Time)
			if remaining > wait {
				wait = remaining
			}
		}
	}
	if wait > alertClientGrace {
		wait = alertClientGrace
	}
	return wait
}

// collectNewEvents filters logins against each mailbox's enabled flag,
// allowlist and seen set. It updates seen in memory and returns one pending
// alert per mailbox and address.
func (s *alertStore) collectNewEvents(events []loginEvent, now time.Time) map[alertKey]*pendingAlert {
	pending := map[alertKey]*pendingAlert{}

	for _, event := range events {
		mc := s.config.Alerting.Mailboxes[event.User]
		if mc == nil || mc.Disabled {
			continue
		}
		seen := s.seenLocked(event.User)
		if s.allowedLocked(event.User, event.IP) {
			continue
		}
		if _, ok := seen[event.IP]; ok {
			continue
		}

		seen[event.IP] = now
		key := alertKey{mailbox: event.User, ip: event.IP}
		p := pending[key]
		if p == nil {
			p = &pendingAlert{mailbox: event.User, ip: event.IP}
			pending[key] = p
		}
		p.events = append(p.events, event)
	}

	return pending
}

// suppressMatchLocked reports the first suppress rule that matches any event in
// the alert. A matched alert is never sent, and the caller drops the seen entry
// so the login is not treated as acknowledged.
func (s *alertStore) suppressMatchLocked(events []loginEvent) (suppressRule, bool) {
	for _, rule := range s.config.Alerting.Suppress {
		for _, event := range events {
			if rule.matches(event.Client, event.Network) {
				return rule, true
			}
		}
	}
	return suppressRule{}, false
}

func buildAlertText(a *loginAlert) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🔐 <b>New login to %s</b>", escape(a.Mailbox))

	shown := 0
	for _, ip := range a.IPs {
		if shown >= alertEventLimit {
			fmt.Fprintf(&b, "\n\n…and %d more address(es)", len(a.IPs)-shown)
			break
		}
		event := firstEventForIP(a.Events, ip)
		fmt.Fprintf(&b, "\n\n<b>%s</b>", escape(ip))
		if event.Network != "" {
			fmt.Fprintf(&b, " — %s", escape(event.Network))
		}
		b.WriteString("\n")
		if !event.Time.IsZero() {
			fmt.Fprintf(&b, "%s · ", escape(event.Time.Format("15:04 UTC")))
		}
		fmt.Fprintf(&b, "%s", escape(event.Kind))
		if event.Client != "" {
			fmt.Fprintf(&b, " · %s", escape(event.Client))
		}
		if containsString(a.Allowed, ip) {
			b.WriteString("\n✅ allowed")
		}
		shown++
	}

	if a.Status == "pending" {
		if len(a.IPs) == 1 {
			b.WriteString("\n\nLocking bans this address, drops all IMAP/POP3 sessions for the mailbox, and rotates the password.")
		} else {
			b.WriteString("\n\nLocking bans the addresses listed above, drops all IMAP/POP3 sessions for the mailbox, and rotates the password.")
		}
	}
	if a.Status == "acknowledged" {
		b.WriteString("\n\n☑️ Acknowledged. The address was not added to the allowlist.")
	}
	if a.Result != "" {
		b.WriteString("\n\n")
		b.WriteString(a.Result)
	}

	return b.String()
}

// buildAlertKeyboard returns an empty keyboard when the alert has no actions
// left, which removes the buttons from an edited message.
func emptyInlineKeyboard() tgbotapi.InlineKeyboardMarkup {
	return tgbotapi.InlineKeyboardMarkup{InlineKeyboard: [][]tgbotapi.InlineKeyboardButton{}}
}

func buildAlertKeyboard(a *loginAlert) tgbotapi.InlineKeyboardMarkup {
	if a.Status != "pending" {
		return emptyInlineKeyboard()
	}

	rows := [][]tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🔒 Lock mailbox", "a|"+a.ID+"|lock"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("☑️ Acknowledge", "a|"+a.ID+"|ack"),
		),
	}

	return tgbotapi.NewInlineKeyboardMarkup(rows...)
}

func firstEventForIP(events []loginEvent, ip string) loginEvent {
	for _, event := range events {
		if event.IP == ip {
			return event
		}
	}
	return loginEvent{IP: ip}
}

func handleAlertCallback(bot *tgbotapi.BotAPI, cb *tgbotapi.CallbackQuery, parts []string) {
	if len(parts) < 3 || cb.Message == nil {
		return
	}

	id, action := parts[1], parts[2]
	alerts.mu.Lock()
	defer alerts.mu.Unlock()

	a := alerts.state.Alerts[id]
	if a == nil {
		editText(bot, cb, "This alert has expired.")
		return
	}
	if cb.Message.Chat.ID != a.ChatID || cb.Message.MessageID != a.MessageID {
		editText(bot, cb, "This alert does not match this chat.")
		return
	}
	if a.Status != "pending" {
		editText(bot, cb, "This alert has already been handled.")
		return
	}

	switch action {
	case "allow":
		editText(bot, cb, "Allow has been removed. Add the address to config.json and mirror it in Terraform.")

	case "lock", "ack":
		editAlertConfirm(bot, a, action)

	case "lock_yes":
		if err := alerts.reloadConfigLocked(); err != nil {
			// Keep the last good config and carry on; a ban is safer than
			// leaving a compromised session alive because the file is broken.
			log.Printf("alerts: reload config before lock: %v", err)
		}
		result, password := lockMailbox(a)
		a.Result = result
		a.Status = "pending"
		if password != "" {
			if err := sendPassword(bot, a, password); err != nil {
				a.Result += "\n❌ Could not send the new password. Press Lock again to retry."
			} else {
				a.Status = "locked"
				alerts.forgetSeenLocked(a.IPs)
			}
		}
		if err := alerts.saveStateLocked(); err != nil {
			log.Printf("save alert state: %v", err)
		}
		audit(cb.From.ID, "alert_lock mailbox=%s ips=%s", a.Mailbox, strings.Join(a.IPs, ","))
		editAlertMessage(bot, a)

	case "ack_yes":
		a.Status = "acknowledged"
		if err := alerts.saveStateLocked(); err != nil {
			log.Printf("save alert state: %v", err)
		}
		audit(cb.From.ID, "alert_acknowledge mailbox=%s", a.Mailbox)
		editAlertMessage(bot, a)

	case "lock_no", "ack_no":
		editAlertMessage(bot, a)

	default:
		editText(bot, cb, "Unknown action.")
	}
}

func editAlertConfirm(bot *tgbotapi.BotAPI, a *loginAlert, action string) {
	edit := tgbotapi.NewEditMessageTextAndMarkup(a.ChatID, a.MessageID, buildConfirmText(a, action), buildConfirmKeyboard(a, action))
	edit.ParseMode = "HTML"
	if _, err := bot.Send(edit); err != nil {
		log.Printf("edit confirm message: %v", err)
	}
}

func buildConfirmText(a *loginAlert, action string) string {
	target := "this address"
	if len(a.IPs) > 0 {
		target = "<b>" + escape(a.IPs[0]) + "</b>"
	}
	if action == "ack" {
		return fmt.Sprintf("☑️ <b>Acknowledge login to %s?</b>\n\nThis closes the alert for %s without adding it to the allowlist. It will not alert again until the seen entry ages out.",
			escape(a.Mailbox), target)
	}
	return fmt.Sprintf("🔒 <b>Lock %s?</b>\n\nThis bans %s, drops all IMAP/POP3 sessions for the mailbox, and rotates the password. Your own devices will be logged out until they use the new password.",
		escape(a.Mailbox), target)
}

func buildConfirmKeyboard(a *loginAlert, action string) tgbotapi.InlineKeyboardMarkup {
	confirmText := "Lock"
	confirmAction := "lock_yes"
	if action == "ack" {
		confirmText = "Acknowledge"
		confirmAction = "ack_yes"
	}
	return tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(confirmText, "a|"+a.ID+"|"+confirmAction),
			tgbotapi.NewInlineKeyboardButtonData("Cancel", "a|"+a.ID+"|"+action+"_no"),
		),
	)
}

func editAlertMessage(bot *tgbotapi.BotAPI, a *loginAlert) {
	edit := tgbotapi.NewEditMessageTextAndMarkup(a.ChatID, a.MessageID, buildAlertText(a), buildAlertKeyboard(a))
	edit.ParseMode = "HTML"
	if _, err := bot.Send(edit); err != nil {
		log.Printf("edit alert message: %v", err)
	}
}

// lockMailbox performs the containment steps and returns a summary for the
// alert message plus the generated password. The password is returned only
// when the rotation succeeded; callers send it in a separate message.
func lockMailbox(a *loginAlert) (string, string) {
	var lines []string
	var targets []string

	for _, ip := range a.IPs {
		if containsString(a.Allowed, ip) || alerts.allowedLocked(a.Mailbox, ip) {
			continue
		}
		if _, err := publicAlertIP(ip); err != nil {
			lines = append(lines, "❌ "+escape(ip)+": "+escape(err.Error()))
			continue
		}
		targets = append(targets, ip)
	}

	if len(targets) == 0 {
		lines = append(lines, "• no addresses left to ban")
	}
	for _, ip := range targets {
		out, err := setup("fail2ban", "ban", ip)
		if err != nil {
			lines = append(lines, "❌ ban "+escape(ip)+": "+escape(truncate(strings.TrimSpace(out), 200)))
			continue
		}
		lines = append(lines, "✅ banned "+escape(ip))
	}

	resetLines, password := rotateMailboxPassword(a.Mailbox)
	lines = append(lines, resetLines...)

	return "🔒 <b>Lock result</b>\n" + strings.Join(lines, "\n"), password
}

// rotateMailboxPassword drops sessions, flushes the auth cache, and rotates the
// password. It returns the per-step result lines and the new password when the
// rotation succeeded.
func rotateMailboxPassword(mailbox string) ([]string, string) {
	var lines []string

	if out, err := dockerExec("doveadm", "kick", mailbox); err != nil {
		lines = append(lines, "❌ drop sessions: "+escape(truncate(strings.TrimSpace(out), 200)))
	} else {
		lines = append(lines, "✅ dropped IMAP/POP3 sessions")
	}
	if out, err := dockerExec("doveadm", "auth", "cache", "flush", mailbox); err != nil {
		lines = append(lines, "❌ flush auth cache: "+escape(truncate(strings.TrimSpace(out), 200)))
	} else {
		lines = append(lines, "✅ flushed auth cache")
	}

	password, err := generatePassword(alertPasswordLength)
	if err != nil {
		lines = append(lines, "❌ generate password: "+escape(err.Error()))
		return lines, ""
	}

	out, err := dockerExecInput(password+"\n"+password+"\n", "setup", "email", "update", mailbox)
	if err != nil {
		lines = append(lines, "❌ rotate password: "+escape(truncate(strings.TrimSpace(out), 200)))
		return lines, ""
	}
	lines = append(lines, "✅ rotated password")

	return lines, password
}

func sendPasswordMessage(bot *tgbotapi.BotAPI, chatID int64, mailbox, password string) error {
	text := fmt.Sprintf("🔑 New password for <b>%s</b>:\n<code>%s</code>\n\nUpdate your devices, then change it to something you'll remember.",
		escape(mailbox), escape(password))

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "HTML"
	if _, err := bot.Send(msg); err != nil {
		log.Printf("send password for %s: %v", mailbox, err)
		return err
	}
	return nil
}

func sendPassword(bot *tgbotapi.BotAPI, a *loginAlert, password string) error {
	return sendPasswordMessage(bot, a.ChatID, a.Mailbox, password)
}

func parseAlertPrefix(raw string) (netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "/") {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid address or range %q", raw)
		}
		return prefix.Masked(), nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid address or range %q", raw)
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

func publicAlertIP(raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("invalid IP %q", raw)
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return netip.Addr{}, fmt.Errorf("%s is not a public unicast address", raw)
	}
	for _, reserved := range reservedAlertPrefixes {
		if reserved.Contains(addr) {
			return netip.Addr{}, fmt.Errorf("%s is a reserved address", raw)
		}
	}
	return addr, nil
}

// Documentation ranges (RFC 5737 and RFC 3849) are deliberately absent: they
// are useful placeholders in tests and banning one is harmless. Private,
// link-local, CGNAT, benchmarking and reserved space is still rejected.
var reservedAlertPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func newAlertID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func generatePassword(length int) (string, error) {
	var b strings.Builder
	limit := big.NewInt(int64(len(passwordAlphabet)))
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		b.WriteByte(passwordAlphabet[n.Int64()])
	}
	return b.String(), nil
}

var (
	userFieldRe   = regexp.MustCompile(`user=<([^>]*)>`)
	ripFieldRe    = regexp.MustCompile(`rip=([0-9a-fA-F:.]+)`)
	clientFieldRe = regexp.MustCompile(`client=[^,]+,`)
	bracketIPRe   = regexp.MustCompile(`\[([0-9a-fA-F:.]+)\]`)
)

func parseLoginEvents(lines []string) []loginEvent {
	var events []loginEvent
	for _, line := range lines {
		if line == "" {
			continue
		}
		ts, msg := parseDockerLogLine(line)

		var kind string
		switch {
		case strings.Contains(msg, "imap-login: Logged in"):
			kind = "imap"
		case strings.Contains(msg, "pop3-login: Logged in"):
			kind = "pop3"
		case strings.Contains(msg, "sasl_method="):
			kind = "smtp"
		default:
			continue
		}

		match := userFieldRe.FindStringSubmatch(msg)
		if len(match) != 2 {
			continue
		}
		user := strings.ToLower(strings.TrimSpace(match[1]))
		if user == "" || user == "unknown" {
			continue
		}
		if !strings.Contains(user, "@") {
			user += "@" + strings.ToLower(cfg.mailDomain)
		}

		ip := ""
		if match := ripFieldRe.FindStringSubmatch(msg); len(match) == 2 {
			ip = match[1]
		} else if field := clientFieldRe.FindString(msg); field != "" {
			if match := bracketIPRe.FindStringSubmatch(field); len(match) == 2 {
				ip = match[1]
			}
		}
		if ip == "" {
			continue
		}
		if _, err := netip.ParseAddr(ip); err != nil {
			continue
		}

		events = append(events, loginEvent{Time: ts, IP: ip, Kind: kind, User: user})
	}
	return events
}

func parseIDEvents(lines []string) map[string]string {
	clients := map[string]string{}
	for _, line := range lines {
		_, msg := parseDockerLogLine(line)
		if !strings.Contains(msg, "imap_id_received") {
			continue
		}
		start := strings.IndexByte(msg, '{')
		if start < 0 {
			continue
		}
		var payload struct {
			Event  string         `json:"event"`
			Fields map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(msg[start:]), &payload); err != nil {
			continue
		}
		if payload.Event != "imap_id_received" {
			continue
		}
		field := func(name string) string {
			if value, ok := payload.Fields[name].(string); ok {
				return strings.TrimSpace(value)
			}
			return ""
		}
		ip := field("remote_ip")
		if ip == "" {
			continue
		}
		label := strings.TrimSpace(strings.Join([]string{field("id_param_name"), field("id_param_version")}, " "))
		if osName := field("id_param_os"); osName != "" && !strings.Contains(strings.ToLower(label), strings.ToLower(osName)) {
			if label == "" {
				label = osName
			} else {
				label += " (" + osName + ")"
			}
		}
		if label != "" {
			clients[ip] = truncate(label, 100)
		}
	}
	return clients
}

func parseDockerLogLine(line string) (time.Time, string) {
	if i := strings.IndexByte(line, ' '); i > 0 {
		if ts, err := time.Parse(time.RFC3339Nano, line[:i]); err == nil {
			return ts, line[i+1:]
		}
	}
	return time.Time{}, line
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}
