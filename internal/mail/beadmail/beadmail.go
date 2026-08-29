// Package beadmail implements [mail.Provider] backed by [beads.Store].
// This is the built-in default mail backend — messages are stored as beads
// with Type="message". No subprocess needed.
package beadmail

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/session"
)

const (
	fromSessionIDMetadataKey = mail.FromSessionIDMetadataKey
	fromDisplayMetadataKey   = mail.FromDisplayMetadataKey
	toSessionIDMetadataKey   = mail.ToSessionIDMetadataKey
	toDisplayMetadataKey     = mail.ToDisplayMetadataKey
)

type messageWriteOps struct {
	owner *Provider
}

type messageReadOps struct {
	owner *Provider
}

type routingOps struct {
	owner *Provider
}

// Provider implements [mail.Provider] using [beads.Store] as the backend.
type Provider struct {
	messageWriteOps
	messageReadOps
	routingOps

	store beads.Store
}

// New returns a beadmail provider backed by the given store.
func New(store beads.Store) *Provider {
	p := &Provider{store: store}
	p.messageWriteOps.owner = p
	p.messageReadOps.owner = p
	p.routingOps.owner = p
	return p
}

// Send creates a message bead with subject in Title and body in Description.
// Returns an error if to is empty: blank recipients produce messages that never
// appear in any inbox but still inflate global counts.
func (o *messageWriteOps) Send(from, to, subject, body string) (mail.Message, error) {
	p := o.owner
	if to == "" {
		return mail.Message{}, fmt.Errorf("beadmail send: recipient is required")
	}
	from, metadata, err := p.resolveSenderRoute(from)
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail send: %w", err)
	}
	threadID := generateThreadID()
	labels := []string{"thread:" + threadID}

	title := subject
	if title == "" && body != "" {
		title = strings.SplitN(body, "\n", 2)[0]
		if len(title) > 80 {
			title = title[:77] + "..."
		}
	}

	b, err := p.store.Create(beads.Bead{
		Title:       title,
		Description: body,
		Type:        "message",
		Assignee:    to,
		From:        from,
		Labels:      labels,
		Metadata:    metadata,
	})
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail send: %w", err)
	}
	return beadToMessage(b), nil
}

func (o *routingOps) resolveSenderRoute(from string) (string, map[string]string, error) {
	p := o.owner
	from = strings.TrimSpace(from)
	if from == "" || from == "human" || p.store == nil {
		return from, nil, nil
	}
	sessionID, err := session.ResolveSessionID(p.store, from)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) || errors.Is(err, session.ErrAmbiguous) {
			return from, nil, nil
		}
		return "", nil, fmt.Errorf("resolving sender %q: %w", from, err)
	}
	b, err := p.store.Get(sessionID)
	if err != nil {
		return "", nil, fmt.Errorf("loading sender session %q: %w", sessionID, err)
	}
	display := senderDisplayAddress(b, from)
	metadata := map[string]string{fromSessionIDMetadataKey: sessionID}
	if display != "" {
		metadata[fromDisplayMetadataKey] = display
	}
	return display, metadata, nil
}

func senderDisplayAddress(b beads.Bead, fallback string) string {
	if alias := strings.TrimSpace(b.Metadata["alias"]); alias != "" {
		return alias
	}
	fallback = strings.TrimSpace(fallback)
	if fallback != "" && fallback != b.ID {
		return fallback
	}
	if name := strings.TrimSpace(b.Metadata["session_name"]); name != "" {
		return name
	}
	if b.ID != "" {
		return b.ID
	}
	return fallback
}

// Inbox returns all unread messages for the recipient.
func (o *messageReadOps) Inbox(recipient string) ([]mail.Message, error) {
	p := o.owner
	return p.filterMessages(recipient, false)
}

// Get retrieves a message by ID without marking it read.
// Returns an error if the bead is not a message type.
func (o *messageReadOps) Get(id string) (mail.Message, error) {
	p := o.owner
	b, err := p.store.Get(id)
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail get: %w", err)
	}
	if b.Type != "message" {
		return mail.Message{}, fmt.Errorf("beadmail get: bead %s is type %q, not message", id, b.Type)
	}
	return beadToMessage(b), nil
}

// Read retrieves a message by ID and marks it as read (adds "read" label).
// The message remains in the store (not closed).
func (o *messageReadOps) Read(id string) (mail.Message, error) {
	p := o.owner
	b, err := p.store.Get(id)
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail read: %w", err)
	}
	if !hasLabel(b.Labels, "read") {
		if err := p.store.Update(id, beads.UpdateOpts{Labels: []string{"read"}}); err != nil {
			return mail.Message{}, fmt.Errorf("beadmail read: marking as read: %w", err)
		}
	}
	msg := beadToMessage(b)
	msg.Read = true
	return msg, nil
}

// MarkRead marks a message as read (adds "read" label).
func (o *messageWriteOps) MarkRead(id string) error {
	p := o.owner
	if _, err := p.store.Get(id); err != nil {
		return fmt.Errorf("beadmail mark-read: %w", err)
	}
	return p.store.Update(id, beads.UpdateOpts{Labels: []string{"read"}})
}

// MarkUnread marks a message as unread (removes "read" label).
func (o *messageWriteOps) MarkUnread(id string) error {
	p := o.owner
	if _, err := p.store.Get(id); err != nil {
		return fmt.Errorf("beadmail mark-unread: %w", err)
	}
	return p.store.Update(id, beads.UpdateOpts{RemoveLabels: []string{"read"}})
}

// Archive closes a message bead without reading it.
func (o *messageWriteOps) Archive(id string) error {
	p := o.owner
	b, err := p.store.Get(id)
	if err != nil {
		return fmt.Errorf("beadmail archive: %w", err)
	}
	if b.Type != "message" {
		return fmt.Errorf("beadmail archive: bead %s is not a message", id)
	}
	if b.Status == "closed" {
		return mail.ErrAlreadyArchived
	}
	if err := p.store.Close(id); err != nil {
		return fmt.Errorf("beadmail archive: %w", err)
	}
	return nil
}

// Delete is an alias for Archive (closes the bead).
func (o *messageWriteOps) Delete(id string) error {
	return o.Archive(id)
}

// All returns all open messages (read and unread) for the recipient.
func (o *messageReadOps) All(recipient string) ([]mail.Message, error) {
	p := o.owner
	return p.filterMessages(recipient, true)
}

// Check returns unread messages for the recipient without marking them read.
func (o *messageReadOps) Check(recipient string) ([]mail.Message, error) {
	p := o.owner
	return p.filterMessages(recipient, false)
}

// Reply creates a reply to an existing message. Inherits ThreadID from the
// original, sets ReplyTo to the original's ID. Reply is addressed to the
// original sender.
func (o *messageWriteOps) Reply(id, from, subject, body string) (mail.Message, error) {
	p := o.owner
	original, err := p.store.Get(id)
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail reply: %w", err)
	}
	to, toSessionID, toDisplay, err := replyRecipient(original)
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail reply: original message %s %w", id, err)
	}
	from, metadata, err := p.resolveSenderRoute(from)
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail reply: %w", err)
	}
	metadata = replyRecipientMetadata(metadata, toSessionID, toDisplay)

	threadID := extractLabel(original.Labels, "thread:")
	if threadID == "" {
		threadID = generateThreadID()
	}

	labels := []string{"thread:" + threadID, "reply-to:" + id}

	b, err := p.store.Create(beads.Bead{
		Title:       deriveReplyTitle(subject, original.Title, body),
		Description: body,
		Type:        "message",
		Assignee:    to, // reply goes back to sender
		From:        from,
		Labels:      labels,
		Metadata:    metadata,
	})
	if err != nil {
		return mail.Message{}, fmt.Errorf("beadmail reply: %w", err)
	}
	return beadToMessage(b), nil
}

func replyRecipient(original beads.Bead) (string, string, string, error) {
	sessionID := strings.TrimSpace(original.Metadata[fromSessionIDMetadataKey])
	display := strings.TrimSpace(original.Metadata[fromDisplayMetadataKey])
	if display == "" {
		display = strings.TrimSpace(original.From)
	}
	recipient := sessionID
	if recipient == "" {
		recipient = strings.TrimSpace(original.From)
	}
	if recipient == "" {
		return "", "", "", fmt.Errorf("has no sender to reply to")
	}
	return recipient, sessionID, display, nil
}

func replyRecipientMetadata(metadata map[string]string, sessionID, display string) map[string]string {
	if metadata == nil {
		metadata = make(map[string]string)
	}
	if sessionID != "" {
		metadata[toSessionIDMetadataKey] = sessionID
	}
	if display != "" {
		metadata[toDisplayMetadataKey] = display
	}
	return metadata
}

// deriveReplyTitle returns a non-empty title for a reply message. Callers
// that go through bd create fail validation ("title is required") if the
// reply's title is empty, so this fallback chain always returns a usable
// string. Precedence: explicit subject → "Re: <original>" (deduped) →
// first line of reply body → literal "(reply)".
func deriveReplyTitle(subject, originalTitle, body string) string {
	if subject != "" {
		return subject
	}
	if originalTitle != "" {
		trimmed := strings.TrimLeft(originalTitle, " \t")
		if strings.HasPrefix(strings.ToLower(trimmed), "re:") {
			return originalTitle
		}
		return "Re: " + originalTitle
	}
	snippet := strings.SplitN(body, "\n", 2)[0]
	if len(snippet) > 80 {
		snippet = snippet[:77] + "..."
	}
	if snippet != "" {
		return snippet
	}
	return "(reply)"
}

// Thread returns all messages sharing a thread ID, ordered by creation time.
func (o *messageReadOps) Thread(threadID string) ([]mail.Message, error) {
	p := o.owner
	bs, err := p.store.List(beads.ListQuery{
		Label: "thread:" + threadID,
		Type:  "message",
		Sort:  beads.SortCreatedAsc,
	})
	if err != nil {
		return nil, fmt.Errorf("beadmail thread: %w", err)
	}
	msgs := make([]mail.Message, len(bs))
	for i, b := range bs {
		msgs[i] = beadToMessage(b)
	}
	// Sort by creation time ascending.
	sort.Slice(msgs, func(i, j int) bool {
		return msgs[i].CreatedAt.Before(msgs[j].CreatedAt)
	})
	return msgs, nil
}

// Count returns (total, unread) message counts for a recipient.
func (o *messageReadOps) Count(recipient string) (int, int, error) {
	p := o.owner
	total, unread, err := p.CountRecipients([]string{recipient})
	if err != nil {
		return 0, 0, fmt.Errorf("beadmail count: %w", err)
	}
	return total, unread, nil
}

// CountRecipients returns deduplicated total and unread counts for all recipient
// routes represented by recipients.
func (o *messageReadOps) CountRecipients(recipients []string) (int, int, error) {
	p := o.owner
	if len(recipients) == 0 {
		return 0, 0, nil
	}
	routes := p.recipientRoutesForAll(recipients)
	candidates, err := p.messageCandidatesForRoutes(routes)
	if err != nil {
		return 0, 0, fmt.Errorf("listing messages: %w", err)
	}
	var total, unread int
	for _, b := range candidates {
		if b.Status != "open" {
			continue
		}
		if len(routes) > 0 && !matchesRecipientRoute(routes, b.Assignee) {
			continue
		}
		total++
		if !hasLabel(b.Labels, "read") {
			unread++
		}
	}
	return total, unread, nil
}

// filterMessages returns open message beads assigned to the recipient.
// When includeRead is false, messages with the "read" label are excluded.
func (o *routingOps) filterMessages(recipient string, includeRead bool) ([]mail.Message, error) {
	p := o.owner
	routes := p.recipientRoutes(recipient)
	candidates, err := p.messageCandidatesForRoutes(routes)
	if err != nil {
		return nil, fmt.Errorf("beadmail: listing beads: %w", err)
	}
	var msgs []mail.Message
	for _, b := range candidates {
		if b.Status != "open" {
			continue
		}
		if len(routes) > 0 && !matchesRecipientRoute(routes, b.Assignee) {
			continue
		}
		if !includeRead && hasLabel(b.Labels, "read") {
			continue
		}
		msgs = append(msgs, beadToMessage(b))
	}
	return msgs, nil
}

// messageCandidates returns message beads relevant to a recipient using
// targeted queries instead of a broad store scan. This avoids timeouts
// on stores with many beads.
//
// For per-recipient queries, list by assignee+type+status — targeted to the
// recipient's open messages. For global queries (recipient==""), falls back
// to type-based listing since no assignee filter can be applied.
//
// Type="message" is the authoritative discriminator; the legacy gc:message
// label supplement was removed in #862 along with writes to that label.
func (o *routingOps) recipientRoutes(recipient string) []string {
	p := o.owner
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return nil
	}
	routes := make([]string, 0, 4)
	routes = appendRecipientRoute(routes, recipient)
	if recipient == "human" || p.store == nil {
		return routes
	}
	matches, err := p.sessionRecipientMatches(recipient)
	if err != nil {
		log.Printf("beadmail: listing sessions for recipient route %q: %v", recipient, err)
		return routes
	}
	if len(matches) > 1 {
		return []string{recipient}
	}
	routes = appendSessionRecipientRoutes(routes, matches)
	return routes
}

func (o *routingOps) sessionRecipientMatches(recipient string) ([]beads.Bead, error) {
	p := o.owner
	sessions, err := p.store.List(beads.ListQuery{Label: session.LabelSession, IncludeClosed: true})
	if err != nil {
		return nil, err
	}
	var liveMatches []beads.Bead
	var closedMatches []beads.Bead
	for _, b := range sessions {
		if !session.IsSessionBeadOrRepairable(b) {
			continue
		}
		if !containsRecipientRoute(sessionAddressesForRecipientRouting(b), recipient) {
			continue
		}
		if b.Status == "closed" {
			closedMatches = append(closedMatches, b)
			continue
		}
		liveMatches = append(liveMatches, b)
	}
	if len(liveMatches) > 0 {
		return liveMatches, nil
	}
	return closedMatches, nil
}

func appendSessionRecipientRoutes(routes []string, matches []beads.Bead) []string {
	for _, b := range matches {
		for _, address := range sessionAddressesForRecipientRouting(b) {
			routes = appendRecipientRoute(routes, address)
		}
	}
	return routes
}

func (o *routingOps) recipientRoutesForAll(recipients []string) []string {
	p := o.owner
	var routes []string
	for _, recipient := range recipients {
		recipientRoutes := p.recipientRoutes(recipient)
		for _, route := range recipientRoutes {
			routes = appendRecipientRoute(routes, route)
		}
	}
	return routes
}

func sessionAddressesForRecipientRouting(b beads.Bead) []string {
	var routes []string
	routes = appendRecipientRoute(routes, b.ID)
	routes = appendRecipientRoute(routes, b.Metadata["alias"])
	routes = appendRecipientRoute(routes, b.Metadata["session_name"])
	for _, alias := range session.AliasHistory(b.Metadata) {
		routes = appendRecipientRoute(routes, alias)
	}
	return routes
}

func appendRecipientRoute(routes []string, route string) []string {
	route = strings.TrimSpace(route)
	if route == "" || containsRecipientRoute(routes, route) {
		return routes
	}
	return append(routes, route)
}

func containsRecipientRoute(routes []string, route string) bool {
	route = strings.TrimSpace(route)
	for _, candidate := range routes {
		if candidate == route {
			return true
		}
	}
	return false
}

func matchesRecipientRoute(routes []string, assignee string) bool {
	for _, route := range routes {
		if assignee == route {
			return true
		}
	}
	return false
}

func (o *routingOps) messageCandidatesForRoutes(routes []string) ([]beads.Bead, error) {
	p := o.owner
	seen := make(map[string]beads.Bead)
	order := make([]string, 0)
	add := func(bs []beads.Bead) {
		for _, b := range bs {
			if !isMessage(b) {
				continue
			}
			if _, ok := seen[b.ID]; !ok {
				order = append(order, b.ID)
			}
			seen[b.ID] = b
		}
	}

	// Primary: targeted query scoped to recipient.
	if len(routes) > 0 {
		for _, route := range routes {
			assigned, err := p.store.List(beads.ListQuery{
				Assignee: route,
				Type:     "message",
				Status:   "open",
			})
			if err != nil {
				return nil, fmt.Errorf("listing by assignee %q: %w", route, err)
			}
			add(assigned)
		}
	} else {
		// No recipient filter — use type-based query for global discovery.
		all, err := p.store.List(beads.ListQuery{Type: "message"})
		if err != nil {
			return nil, fmt.Errorf("listing message beads: %w", err)
		}
		add(all)
	}

	result := make([]beads.Bead, 0, len(order))
	for _, id := range order {
		result = append(result, seen[id])
	}
	return result, nil
}

// isMessage reports whether the bead is a message. Type="message" is the
// authoritative discriminator; the legacy gc:message label is no longer read.
func isMessage(b beads.Bead) bool {
	return b.Type == "message"
}

// beadToMessage converts a bead to a mail.Message.
func beadToMessage(b beads.Bead) mail.Message {
	from := b.From
	if display := strings.TrimSpace(b.Metadata[fromDisplayMetadataKey]); display != "" {
		from = display
	}
	to := b.Assignee
	if display := strings.TrimSpace(b.Metadata[toDisplayMetadataKey]); display != "" {
		to = display
	}
	return mail.Message{
		ID:        b.ID,
		From:      from,
		To:        to,
		Subject:   b.Title,
		Body:      b.Description,
		CreatedAt: b.CreatedAt,
		Read:      hasLabel(b.Labels, "read"),
		ThreadID:  extractLabel(b.Labels, "thread:"),
		ReplyTo:   extractLabel(b.Labels, "reply-to:"),
		Priority:  extractPriority(b.Labels),
		CC:        extractCC(b.Labels),
	}
}

// hasLabel reports whether labels contains the target string.
func hasLabel(labels []string, target string) bool {
	for _, l := range labels {
		if l == target {
			return true
		}
	}
	return false
}

// extractLabel returns the value after the prefix from the first matching
// label, or "" if none match. E.g. "thread:abc" with prefix "thread:" → "abc".
func extractLabel(labels []string, prefix string) string {
	for _, l := range labels {
		if strings.HasPrefix(l, prefix) {
			return l[len(prefix):]
		}
	}
	return ""
}

// extractPriority parses a "priority:N" label, returning 0 if not found.
func extractPriority(labels []string) int {
	s := extractLabel(labels, "priority:")
	if s == "" {
		return 0
	}
	n, _ := strconv.Atoi(s)
	return n
}

// extractCC extracts CC recipients from "cc:<addr>" labels.
func extractCC(labels []string) []string {
	var result []string
	for _, l := range labels {
		if strings.HasPrefix(l, "cc:") {
			result = append(result, l[3:])
		}
	}
	return result
}

// generateThreadID returns a unique thread identifier.
func generateThreadID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		// Fallback: should never happen.
		return "thread-fallback"
	}
	return fmt.Sprintf("thread-%x", b)
}

// Compile-time interface check.
var _ mail.Provider = (*Provider)(nil)
