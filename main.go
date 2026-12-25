// Command dms-admin-bot is a Telegram bot that manages docker-mailserver
// aliases. It runs commands against the mail server container and exposes
// list/add/delete operations over Telegram, restricted to a single owner.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	appName        = "dms-admin-bot"
	execTimeout    = 30 * time.Second
	aliasesPerPage = 10
	// aliasFile is the docker-mailserver virtual alias database inside the
	// container. Reading it directly avoids depending on `setup alias list`
	// output formatting, which varies between docker-mailserver versions.
	aliasFile = "/tmp/docker-mailserver/postfix-virtual.cf"
	// accountsFile is the docker-mailserver mailbox account database inside
	// the container. aliasAdd reads it to refuse aliases whose target is
	// neither a real mailbox nor another alias.
	accountsFile = "/tmp/docker-mailserver/postfix-accounts.cf"
)

type config struct {
	token          string
	userID         int64
	mailContainer  string
	mailDomain     string
	defaultMailbox string
	stateDir       string
	alertChatID    int64
}

type alias struct {
	address    string
	recipients []string
}

type deleteRequest struct {
	aliasAddr   string
	mailboxAddr string
}

var (
	cfg config

	// localPartRe matches the local part of an email address before the "@".
	localPartRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

	// domainRe matches a mail domain, one or more dot-separated labels. It is
	// used to validate external addresses given to /alias_add in full form.
	domainRe = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,}$`)

	// dockerExec runs a command inside the mail container. It is a variable so
	// tests can substitute a fake.
	dockerExec = func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
		defer cancel()
		cmdArgs := append([]string{"exec", cfg.mailContainer}, args...)
		out, err := exec.CommandContext(ctx, "docker", cmdArgs...).CombinedOutput()
		return string(out), err
	}

	// listFilters remembers the mailbox filter of each /alias_list message so
	// pagination callbacks re-render with the same filter. It is bounded to
	// avoid unbounded growth. Updates are handled sequentially, so no locking
	// is needed.
	listFilters = map[int]string{}

	// pendingDelete holds alias deletions awaiting confirmation, keyed by the
	// confirmation message id.
	pendingDelete = map[int]deleteRequest{}

	// pendingPasswordReset holds password resets awaiting confirmation, keyed
	// by the confirmation message id.
	pendingPasswordReset = map[int]string{}

	// lastUnauthorizedLog throttles log output from spammers so one flooded
	// user produces at most one log line per minute.
	lastUnauthorizedLog = map[int64]time.Time{}
)

// redactingWriter replaces sensitive values in log output before writing it.
// The Telegram bot library logs errors with the full request URL, which
// contains the bot token.
type redactingWriter struct {
	out     io.Writer
	secrets []string
}

func (w redactingWriter) Write(p []byte) (int, error) {
	b := p
	for _, secret := range w.secrets {
		if secret != "" {
			b = bytes.ReplaceAll(b, []byte(secret), []byte("[REDACTED]"))
		}
	}
	if _, err := w.out.Write(b); err != nil {
		return 0, err
	}
	return len(p), nil
}

func main() {
	if err := loadConfig(); err != nil {
		log.Fatalf("config: %v", err)
	}
	log.SetOutput(redactingWriter{out: os.Stderr, secrets: []string{cfg.token}})

	store, err := newAlertStore(cfg.stateDir)
	if err != nil {
		log.Fatalf("alerts: %v", err)
	}
	alerts = store

	bot, err := tgbotapi.NewBotAPI(cfg.token)
	if err != nil {
		log.Fatalf("telegram: %v", err)
	}
	log.Printf("authorized on account %s", bot.Self.UserName)

	if err := registerCommands(bot); err != nil {
		log.Printf("failed to register commands: %v", err)
	}

	go alerts.pollLoop(bot)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := bot.GetUpdatesChan(u)
	for update := range updates {
		switch {
		case update.Message != nil:
			handleMessage(bot, update.Message)
		case update.CallbackQuery != nil:
			handleCallback(bot, update.CallbackQuery)
		}
	}
}

func loadConfig() error {
	var err error
	cfg.token = strings.TrimSpace(os.Getenv("BOT_TOKEN"))
	cfg.mailContainer = strings.TrimSpace(os.Getenv("MAIL_CONTAINER"))
	cfg.mailDomain = strings.TrimSpace(os.Getenv("MAIL_DOMAIN"))

	if cfg.token == "" {
		return fmt.Errorf("BOT_TOKEN is required")
	}
	if cfg.mailContainer == "" {
		return fmt.Errorf("MAIL_CONTAINER is required")
	}
	if cfg.mailDomain == "" {
		return fmt.Errorf("MAIL_DOMAIN is required")
	}
	cfg.defaultMailbox = ""
	if raw := strings.TrimSpace(os.Getenv("DEFAULT_MAILBOX")); raw != "" {
		addr, _, err := resolveMailbox(raw)
		if err != nil {
			return fmt.Errorf("DEFAULT_MAILBOX: %w", err)
		}
		cfg.defaultMailbox = addr
	}
	cfg.userID, err = strconv.ParseInt(strings.TrimSpace(os.Getenv("BOT_USER_ID")), 10, 64)
	if err != nil {
		return fmt.Errorf("BOT_USER_ID must be an integer: %w", err)
	}
	if cfg.userID == 0 {
		return fmt.Errorf("BOT_USER_ID is required")
	}

	cfg.stateDir = strings.TrimSpace(os.Getenv("STATE_DIR"))
	if cfg.stateDir == "" {
		cfg.stateDir = "/var/lib/dms-admin-bot"
	}
	cfg.alertChatID = cfg.userID
	if raw := strings.TrimSpace(os.Getenv("ALERT_CHAT_ID")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("ALERT_CHAT_ID must be an integer: %w", err)
		}
		cfg.alertChatID = id
	}
	return nil
}

// setup executes `setup <args...>` inside the mail container.
func setup(args ...string) (string, error) {
	return dockerExec(append([]string{"setup"}, args...)...)
}

// readAliases returns the aliases stored in the container's virtual alias
// database. A missing or empty database is reported as no aliases.
func readAliases() ([]alias, error) {
	out, err := dockerExec("sh", "-c", "cat "+aliasFile+" 2>/dev/null || true")
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, out)
	}
	return parseAliases(out), nil
}

// readAccounts returns the set of mailbox addresses in the container's
// account database. It fails closed: a missing database is an error rather
// than "no mailboxes", because then no alias target could be verified.
func readAccounts() (map[string]bool, error) {
	out, err := dockerExec("sh", "-c", "test -f "+accountsFile+" && cat "+accountsFile)
	if err != nil {
		return nil, fmt.Errorf("mailbox database %s not found in container", accountsFile)
	}
	accounts := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, "|"); i != -1 {
			line = line[:i]
		}
		accounts[strings.ToLower(strings.TrimSpace(line))] = true
	}
	return accounts, nil
}

// mailboxExists reports whether addr is a valid alias target: a real mailbox
// account or another alias. Both resolve through Postfix, which follows
// alias chains, so either is safe to forward to.
func mailboxExists(addr string) (bool, error) {
	accounts, err := readAccounts()
	if err != nil {
		return false, err
	}
	if accounts[strings.ToLower(addr)] {
		return true, nil
	}
	aliases, err := readAliases()
	if err != nil {
		return false, err
	}
	for _, a := range aliases {
		if strings.EqualFold(a.address, addr) {
			return true, nil
		}
	}
	return false, nil
}

// mappingExists reports whether aliasAddr forwards to mailboxAddr, so callers
// can avoid offering to delete a mapping that is not there.
func mappingExists(aliasAddr, mailboxAddr string) (bool, error) {
	aliases, err := readAliases()
	if err != nil {
		return false, err
	}
	for _, a := range aliases {
		if !strings.EqualFold(a.address, aliasAddr) {
			continue
		}
		for _, r := range a.recipients {
			if strings.EqualFold(r, mailboxAddr) {
				return true, nil
			}
		}
	}
	return false, nil
}

func handleMessage(bot *tgbotapi.BotAPI, msg *tgbotapi.Message) {
	if !authorized(msg.From) {
		logUnauthorized(msg.From)
		return
	}
	if !msg.IsCommand() {
		return
	}
	audit(msg.From.ID, "command=%s args=%q", msg.Command(), msg.CommandArguments())
	switch msg.Command() {
	case "start":
		sendText(bot, msg.Chat.ID, welcomeText())
	case "help":
		sendText(bot, msg.Chat.ID, helpText())
	case "alias_list":
		aliasList(bot, msg.Chat.ID, msg.CommandArguments())
	case "alias_add":
		aliasAdd(bot, msg.Chat.ID, msg.From.ID, msg.CommandArguments())
	case "alias_delete":
		aliasDelete(bot, msg.Chat.ID, msg.From.ID, msg.CommandArguments())
	case "password_reset":
		passwordReset(bot, msg.Chat.ID, msg.From.ID, msg.CommandArguments())
	default:
		sendText(bot, msg.Chat.ID, "Unknown command.\n"+helpText())
	}
}

func aliasAdd(bot *tgbotapi.BotAPI, chatID, userID int64, args string) {
	fields := strings.Fields(args)
	if len(fields) < 1 || len(fields) > 2 {
		sendText(bot, chatID, "Usage: /alias_add &lt;alias&gt; [mailbox]")
		return
	}

	aliasLocal, err := normalizeLocalPart(fields[0])
	if err != nil {
		sendText(bot, chatID, "Invalid alias: "+err.Error())
		return
	}
	mailbox := mailboxArg(fields)
	if mailbox == "" {
		sendText(bot, chatID, "No mailbox given and DEFAULT_MAILBOX is not set.\nUsage: /alias_add &lt;alias&gt; [mailbox]")
		return
	}
	mailboxAddr, local, err := resolveMailbox(mailbox)
	if err != nil {
		sendText(bot, chatID, "Invalid mailbox: "+err.Error())
		return
	}

	aliasAddr := fmt.Sprintf("%s@%s", aliasLocal, cfg.mailDomain)

	if local {
		if exists, err := mailboxExists(mailboxAddr); err != nil {
			sendText(bot, chatID, "Failed to verify <b>"+escape(mailboxAddr)+"</b>:\n<code>"+escape(err.Error())+"</code>")
			return
		} else if !exists {
			sendText(bot, chatID, "Mailbox <b>"+escape(mailboxAddr)+"</b> does not exist. Create the account or alias first.")
			return
		}
	}

	if out, err := setup("alias", "add", aliasAddr, mailboxAddr); err != nil {
		sendText(bot, chatID, "Failed to add alias:\n<code>"+escape(out)+"</code>")
		return
	}
	audit(userID, "alias_add alias=%s mailbox=%s", aliasAddr, mailboxAddr)
	sendText(bot, chatID, fmt.Sprintf("Added <b>%s</b> → <b>%s</b>", escape(aliasAddr), escape(mailboxAddr)))
}

func aliasDelete(bot *tgbotapi.BotAPI, chatID, userID int64, args string) {
	fields := strings.Fields(args)
	if len(fields) < 1 || len(fields) > 2 {
		sendText(bot, chatID, "Usage: /alias_delete &lt;alias&gt; [mailbox]")
		return
	}

	aliasLocal, err := normalizeLocalPart(fields[0])
	if err != nil {
		sendText(bot, chatID, "Invalid alias: "+err.Error())
		return
	}
	mailbox := mailboxArg(fields)
	if mailbox == "" {
		sendText(bot, chatID, "No mailbox given and DEFAULT_MAILBOX is not set.\nUsage: /alias_delete &lt;alias&gt; [mailbox]")
		return
	}
	mailboxAddr, _, err := resolveMailbox(mailbox)
	if err != nil {
		sendText(bot, chatID, "Invalid mailbox: "+err.Error())
		return
	}

	aliasAddr := fmt.Sprintf("%s@%s", aliasLocal, cfg.mailDomain)

	if exists, err := mappingExists(aliasAddr, mailboxAddr); err != nil {
		sendText(bot, chatID, "Failed to read aliases:\n<code>"+escape(err.Error())+"</code>")
		return
	} else if !exists {
		sendText(bot, chatID, fmt.Sprintf("<b>%s</b> → <b>%s</b> does not exist.", escape(aliasAddr), escape(mailboxAddr)))
		return
	}

	row := tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("✅ Yes, delete", "confirm_del"),
		tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "cancel_del"),
	)
	msg := tgbotapi.NewMessage(chatID, fmt.Sprintf("Delete <b>%s</b> → <b>%s</b>?", escape(aliasAddr), escape(mailboxAddr)))
	msg.ParseMode = "HTML"
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(row)

	sent, err := bot.Send(msg)
	if err != nil {
		log.Printf("send message: %v", err)
		return
	}
	if len(pendingDelete) >= 1000 {
		pendingDelete = map[int]deleteRequest{}
	}
	pendingDelete[sent.MessageID] = deleteRequest{aliasAddr: aliasAddr, mailboxAddr: mailboxAddr}
	audit(userID, "alias_delete_request alias=%s mailbox=%s", aliasAddr, mailboxAddr)
}

func aliasList(bot *tgbotapi.BotAPI, chatID int64, args string) {
	filter := listFilter(args)
	if filter != "" {
		var err error
		if filter, err = normalizeFilter(filter); err != nil {
			sendText(bot, chatID, "Invalid mailbox: "+err.Error())
			return
		}
	}
	renderAliases(bot, chatID, 0, 0, filter)
}

// listFilter returns the mailbox filter for /alias_list. "*" lists every alias
// (an empty filter); an omitted mailbox falls back to the configured default;
// anything else is used as-is.
func listFilter(args string) string {
	switch filter := strings.TrimSpace(args); filter {
	case "*":
		return ""
	case "":
		return cfg.defaultMailbox
	default:
		return filter
	}
}

// renderAliases renders a single page of aliases, optionally filtered to those
// that forward to the given mailbox. A messageID of 0 sends a new message;
// otherwise the existing message is edited in place.
func renderAliases(bot *tgbotapi.BotAPI, chatID int64, messageID, page int, filter string) {
	aliases, err := readAliases()
	if err != nil {
		sendText(bot, chatID, "Failed to read aliases:\n<code>"+escape(err.Error())+"</code>")
		return
	}
	if filter != "" {
		aliases = filterAliases(aliases, filter)
	}
	sort.Slice(aliases, func(i, j int) bool { return aliases[i].address < aliases[j].address })

	if len(aliases) == 0 {
		renderEmptyAliases(bot, chatID, messageID, filter)
		return
	}

	text, nav, _, _ := renderAliasPage(aliases, page, filter)
	kb := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(nav...))

	if messageID == 0 {
		msg := tgbotapi.NewMessage(chatID, text)
		msg.ParseMode = "HTML"
		msg.ReplyMarkup = kb
		sent, err := bot.Send(msg)
		if err != nil {
			log.Printf("send message: %v", err)
			return
		}
		storeFilter(sent.MessageID, filter)
		return
	}

	storeFilter(messageID, filter)
	edit := tgbotapi.NewEditMessageTextAndMarkup(chatID, messageID, text, kb)
	edit.ParseMode = "HTML"
	if _, err := bot.Send(edit); err != nil {
		log.Printf("edit message: %v", err)
	}
}

// renderAliasPage builds the message text and navigation buttons for one page
// of aliases. It returns the clamped page that is actually shown.
func renderAliasPage(aliases []alias, page int, filter string) (text string, nav []tgbotapi.InlineKeyboardButton, shownPage, totalPages int) {
	if len(aliases) == 0 {
		return "No aliases configured.", nil, 0, 1
	}
	totalPages = (len(aliases) + aliasesPerPage - 1) / aliasesPerPage
	shownPage = clamp(page, 0, totalPages-1)
	start := shownPage * aliasesPerPage
	end := min(start+aliasesPerPage, len(aliases))

	var b strings.Builder
	if filter != "" {
		fmt.Fprintf(&b, "%d alias(es) for <b>%s</b> · page %d/%d:\n", len(aliases), escape(filter), shownPage+1, totalPages)
	} else {
		fmt.Fprintf(&b, "%d alias(es) · page %d/%d:\n", len(aliases), shownPage+1, totalPages)
	}
	for _, a := range aliases[start:end] {
		fmt.Fprintf(&b, "• <b>%s</b> → %s\n", escape(a.address), escape(strings.Join(a.recipients, ", ")))
	}

	if shownPage > 0 {
		nav = append(nav, tgbotapi.NewInlineKeyboardButtonData("⬅️", fmt.Sprintf("page|%d", shownPage-1)))
	}
	nav = append(nav, tgbotapi.NewInlineKeyboardButtonData(fmt.Sprintf("%d/%d", shownPage+1, totalPages), "noop"))
	if shownPage < totalPages-1 {
		nav = append(nav, tgbotapi.NewInlineKeyboardButtonData("➡️", fmt.Sprintf("page|%d", shownPage+1)))
	}
	return b.String(), nav, shownPage, totalPages
}

func renderEmptyAliases(bot *tgbotapi.BotAPI, chatID int64, messageID int, filter string) {
	text := "No aliases configured."
	if filter != "" {
		text = fmt.Sprintf("No aliases for <b>%s</b>.", escape(filter))
	}
	if messageID == 0 {
		sendText(bot, chatID, text)
		return
	}
	edit := tgbotapi.NewEditMessageText(chatID, messageID, text)
	edit.ParseMode = "HTML"
	if _, err := bot.Send(edit); err != nil {
		log.Printf("edit message: %v", err)
	}
}

func storeFilter(messageID int, filter string) {
	if len(listFilters) >= 1000 {
		listFilters = map[int]string{}
	}
	listFilters[messageID] = filter
}

// filterAliases keeps only aliases that forward to the given mailbox. The
// filter is either a local part (matches any domain) or a full email address.
func filterAliases(aliases []alias, filter string) []alias {
	filter = strings.ToLower(filter)
	var filtered []alias
	for _, a := range aliases {
		for _, r := range a.recipients {
			recipient := strings.ToLower(r)
			local := recipient
			if i := strings.Index(local, "@"); i != -1 {
				local = local[:i]
			}
			if recipient == filter || local == filter {
				filtered = append(filtered, a)
				break
			}
		}
	}
	return filtered
}

// parseAliases parses a postfix-virtual.cf database: one "<alias> <recipient>"
// pair per line, with optional comma-separated recipients and '#' comments.
// A "* " prefix (used by `setup alias list`) is tolerated.
func parseAliases(out string) []alias {
	var aliases []alias
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "* "))
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		a := alias{address: fields[0]}
		for _, r := range strings.Split(strings.Join(fields[1:], ","), ",") {
			if r = strings.TrimSpace(r); r != "" {
				a.recipients = append(a.recipients, r)
			}
		}
		aliases = append(aliases, a)
	}
	return aliases
}

func handleCallback(bot *tgbotapi.BotAPI, cb *tgbotapi.CallbackQuery) {
	if !authorized(cb.From) {
		return
	}
	parts := strings.Split(cb.Data, "|")
	toast := ""
	if len(parts) >= 3 && parts[0] == "a" && parts[2] == "lock_yes" {
		toast = "Locking…"
	}
	bot.Request(tgbotapi.NewCallback(cb.ID, toast))
	if cb.Message == nil {
		return
	}

	switch parts[0] {
	case "noop":
	case "a":
		handleAlertCallback(bot, cb, parts)
	case "page":
		if len(parts) != 2 {
			return
		}
		page, err := strconv.Atoi(parts[1])
		if err != nil {
			return
		}
		renderAliases(bot, cb.Message.Chat.ID, cb.Message.MessageID, page, listFilters[cb.Message.MessageID])
	case "confirm_del":
		confirmDelete(bot, cb)
	case "cancel_del":
		delete(pendingDelete, cb.Message.MessageID)
		editText(bot, cb, "Cancelled.")
	case "pwreset_yes":
		confirmPasswordReset(bot, cb)
	case "pwreset_no":
		delete(pendingPasswordReset, cb.Message.MessageID)
		editText(bot, cb, "Cancelled.")
	}
}

func confirmDelete(bot *tgbotapi.BotAPI, cb *tgbotapi.CallbackQuery) {
	req, ok := pendingDelete[cb.Message.MessageID]
	delete(pendingDelete, cb.Message.MessageID)
	if !ok {
		editText(bot, cb, "Nothing to delete.")
		return
	}

	if out, err := setup("alias", "del", req.aliasAddr, req.mailboxAddr); err != nil {
		editText(bot, cb, "Failed to delete <b>"+escape(req.aliasAddr)+"</b>:\n<code>"+escape(out)+"</code>")
		return
	}
	audit(cb.From.ID, "alias_delete alias=%s mailbox=%s", req.aliasAddr, req.mailboxAddr)
	editText(bot, cb, "Deleted <b>"+escape(req.aliasAddr)+"</b> → <b>"+escape(req.mailboxAddr)+"</b>")
}

func passwordReset(bot *tgbotapi.BotAPI, chatID, userID int64, args string) {
	arg := strings.TrimSpace(args)
	if arg == "" {
		sendText(bot, chatID, "Usage: /password_reset &lt;mailbox&gt;")
		return
	}
	addr, err := resolveLocalMailbox(arg)
	if err != nil {
		sendText(bot, chatID, escape(err.Error()))
		return
	}

	row := tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("Reset", "pwreset_yes"),
		tgbotapi.NewInlineKeyboardButtonData("Cancel", "pwreset_no"),
	)
	msg := tgbotapi.NewMessage(chatID, fmt.Sprintf("Reset password for <b>%s</b>?\n\nThis drops all IMAP/POP3 sessions and sends the new password in a separate message.", escape(addr)))
	msg.ParseMode = "HTML"
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(row)

	sent, err := bot.Send(msg)
	if err != nil {
		log.Printf("send password reset confirmation: %v", err)
		return
	}
	if len(pendingPasswordReset) >= 1000 {
		pendingPasswordReset = map[int]string{}
	}
	pendingPasswordReset[sent.MessageID] = addr
	audit(userID, "password_reset_request mailbox=%s", addr)
}

func confirmPasswordReset(bot *tgbotapi.BotAPI, cb *tgbotapi.CallbackQuery) {
	addr, ok := pendingPasswordReset[cb.Message.MessageID]
	delete(pendingPasswordReset, cb.Message.MessageID)
	if !ok {
		editText(bot, cb, "Nothing to reset.")
		return
	}

	lines, password := rotateMailboxPassword(addr)
	result := "🔑 <b>Password reset for " + escape(addr) + "</b>\n" + strings.Join(lines, "\n")
	if password != "" {
		if err := sendPasswordMessage(bot, cb.Message.Chat.ID, addr, password); err != nil {
			result += "\n❌ Could not send the new password. Run /password_reset again."
		}
	}
	audit(cb.From.ID, "password_reset mailbox=%s", addr)
	editText(bot, cb, result)
}

func clamp(n, lo, hi int) int {
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

func normalizeLocalPart(arg string) (string, error) {
	arg = strings.TrimSpace(strings.ToLower(arg))
	if strings.Count(arg, "@") > 1 {
		return "", fmt.Errorf("invalid local part %q", arg)
	}
	if i := strings.Index(arg, "@"); i != -1 {
		arg = arg[:i]
	}
	if !localPartRe.MatchString(arg) {
		return "", fmt.Errorf("invalid local part %q", arg)
	}
	return arg, nil
}

// normalizeEmail validates and lowercases a full email address.
func normalizeEmail(arg string) (string, error) {
	arg = strings.TrimSpace(strings.ToLower(arg))
	if strings.Count(arg, "@") != 1 {
		return "", fmt.Errorf("invalid email address %q", arg)
	}
	local, domain, _ := strings.Cut(arg, "@")
	if !localPartRe.MatchString(local) || !domainRe.MatchString(domain) {
		return "", fmt.Errorf("invalid email address %q", arg)
	}
	return arg, nil
}

// mailboxArg returns the mailbox argument for /alias_add and /alias_delete: the
// explicit second field when given, otherwise the configured default mailbox. It
// returns an empty string when neither is available.
func mailboxArg(fields []string) string {
	if len(fields) == 2 {
		return fields[1]
	}
	return cfg.defaultMailbox
}

// resolveMailbox turns a /alias_add or /alias_delete mailbox argument into a
// full address. A bare local part means a mailbox on MAIL_DOMAIN (local=true);
// a full address is used as-is, and local is true only when its domain is
// MAIL_DOMAIN, so callers can skip the existence check for external targets.
func resolveMailbox(arg string) (addr string, local bool, err error) {
	arg = strings.TrimSpace(strings.ToLower(arg))
	if strings.Contains(arg, "@") {
		addr, err = normalizeEmail(arg)
		if err != nil {
			return "", false, err
		}
		_, domain, _ := strings.Cut(addr, "@")
		return addr, strings.EqualFold(domain, cfg.mailDomain), nil
	}
	localPart, err := normalizeLocalPart(arg)
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("%s@%s", localPart, cfg.mailDomain), true, nil
}

// resolveLocalMailbox resolves a local mailbox and verifies that it exists in
// the account database. It is used for actions that must not target aliases or
// external addresses.
func resolveLocalMailbox(arg string) (string, error) {
	addr, local, err := resolveMailbox(arg)
	if err != nil {
		return "", err
	}
	if !local {
		return "", fmt.Errorf("%s is not a local mailbox", addr)
	}
	accounts, err := readAccounts()
	if err != nil {
		return "", err
	}
	if !accounts[addr] {
		return "", fmt.Errorf("mailbox %s does not exist", addr)
	}
	return addr, nil
}

// normalizeFilter validates a /alias_list mailbox filter, which is either a
// local part or a full email address.
func normalizeFilter(arg string) (string, error) {
	arg = strings.TrimSpace(strings.ToLower(arg))
	if strings.Contains(arg, "@") {
		return normalizeEmail(arg)
	}
	return normalizeLocalPart(arg)
}

func authorized(u *tgbotapi.User) bool {
	return u != nil && u.ID == cfg.userID
}

// audit logs an audited action together with the actor's Telegram user id. The
// standard log package prepends a date and time to every line.
func audit(userID int64, format string, args ...any) {
	log.Printf("audit user=%d "+format, append([]any{userID}, args...)...)
}

// logUnauthorized records an ignored message. Log output is throttled per user
// (user ID 0 covers messages with no sender) so a spam flood can't grow the
// container logs unboundedly, while a real misconfiguration stays diagnosable.
func logUnauthorized(u *tgbotapi.User) {
	var id int64
	if u != nil {
		id = u.ID
	}
	now := time.Now()
	if last, ok := lastUnauthorizedLog[id]; ok && now.Sub(last) < time.Minute {
		return
	}
	if len(lastUnauthorizedLog) >= 1000 {
		lastUnauthorizedLog = map[int64]time.Time{}
	}
	lastUnauthorizedLog[id] = now
	log.Printf("ignoring message from unauthorized user %d", id)
}

func sendText(bot *tgbotapi.BotAPI, chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "HTML"
	if _, err := bot.Send(msg); err != nil {
		log.Printf("send message: %v", err)
	}
}

func editText(bot *tgbotapi.BotAPI, cb *tgbotapi.CallbackQuery, text string) {
	msg := tgbotapi.NewEditMessageTextAndMarkup(cb.Message.Chat.ID, cb.Message.MessageID, text, emptyInlineKeyboard())
	msg.ParseMode = "HTML"
	if _, err := bot.Send(msg); err != nil {
		log.Printf("edit message: %v", err)
	}
}

func escape(s string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
	)
	return replacer.Replace(s)
}

func registerCommands(bot *tgbotapi.BotAPI) error {
	commands := []tgbotapi.BotCommand{
		{Command: "alias_list", Description: "List aliases: /alias_list [mailbox|*]"},
		{Command: "alias_add", Description: "Add an alias: /alias_add <alias> [mailbox]"},
		{Command: "alias_delete", Description: "Delete an alias: /alias_delete <alias> [mailbox]"},
		{Command: "password_reset", Description: "Reset a mailbox password: /password_reset <mailbox>"},
		{Command: "help", Description: "Show the available commands"},
	}
	_, err := bot.Request(tgbotapi.NewSetMyCommands(commands...))
	return err
}

func welcomeText() string {
	return "Welcome to your docker-mailserver admin bot.\nUse /help to see the available commands."
}

func helpText() string {
	defaultNote := ""
	if cfg.defaultMailbox != "" {
		defaultNote = fmt.Sprintf("&lt;mailbox&gt; defaults to <b>%s</b> when omitted.", escape(cfg.defaultMailbox))
	}
	return fmt.Sprintf(`<b>%s</b> — manage docker-mailserver aliases and login alerts.

Commands:
/alias_list [mailbox|*] — list aliases for one mailbox (* lists all)
/alias_add &lt;alias&gt; [mailbox] — create an alias → mailbox
/alias_delete &lt;alias&gt; [mailbox] — remove an alias → mailbox mapping (asks for confirmation)
/password_reset &lt;mailbox&gt; — generate a new password and drop sessions
%s
&lt;mailbox&gt; is a local part (e.g. admin) or a full external address
(e.g. someone@external.example).

Login alerts are configured in the bot's config.json. New-login messages
offer Lock mailbox and Acknowledge actions, both with a confirmation step.

Examples:
/alias_add support admin     → support@%s → admin@%s
/alias_add support someone@external.example
/alias_delete support admin
`,
		appName,
		defaultNote,
		cfg.mailDomain,
		cfg.mailDomain,
	)
}
