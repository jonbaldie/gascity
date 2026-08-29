package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
)

var (
	// ErrInvalidSessionName reports a malformed explicit session name.
	ErrInvalidSessionName = errors.New("invalid session name")
	// ErrSessionNameExists reports that a session name is already reserved by
	// another session bead and therefore cannot be reused.
	ErrSessionNameExists = errors.New("session name already exists")
	// ErrInvalidSessionAlias reports a malformed human-chosen session alias.
	ErrInvalidSessionAlias = errors.New("invalid session alias")
	// ErrSessionAliasExists reports that a live session already owns the alias.
	ErrSessionAliasExists = errors.New("session alias already exists")
)

var (
	sessionNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
	// sessionAliasPattern allows dots so that V2 import-bound identities
	// (e.g. "gastown.mayor") are legal as user-facing session aliases.
	// Session names themselves stay tmux-safe via SanitizeQualifiedNameForSession.
	sessionAliasPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*(/[a-zA-Z0-9][a-zA-Z0-9_.-]*)*$`)
	sessionIDPattern    = regexp.MustCompile(`^gc-[0-9]+$`)
)

const (
	explicitSessionNameMaxLen = 64
	autoSessionNamePrefix     = "s-"
)

type sessionIdentifierReservationLockEntry struct {
	mu   sync.Mutex
	refs atomic.Int64
}

var sessionIdentifierReservationLocks sync.Map

// IsSessionNameSyntaxValid reports whether a persisted session_name uses the
// allowed character set. It intentionally does not enforce explicit-name-only
// business rules like reserved prefixes.
func IsSessionNameSyntaxValid(name string) bool {
	return sessionNamePattern.MatchString(name)
}

// ValidateExplicitName validates a human-chosen session name. Empty means
// "let the system derive one".
func ValidateExplicitName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if len(name) > explicitSessionNameMaxLen {
		return "", fmt.Errorf("%w: %q exceeds max length %d", ErrInvalidSessionName, name, explicitSessionNameMaxLen)
	}
	if strings.HasPrefix(name, autoSessionNamePrefix) {
		return "", fmt.Errorf("%w: %q uses reserved prefix %q", ErrInvalidSessionName, name, autoSessionNamePrefix)
	}
	if !IsSessionNameSyntaxValid(name) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSessionName, name)
	}
	return name, nil
}

// GenerateAdhocExplicitName produces a tmux-safe explicit session name for
// multi-session templates that are materialized without a user alias.
func GenerateAdhocExplicitName(base string) (string, error) {
	token, err := GenerateSessionKey()
	if err != nil {
		return "", fmt.Errorf("generate pooled session identity: %w", err)
	}
	compact := strings.ReplaceAll(token, "-", "")
	if len(compact) > 10 {
		compact = compact[:10]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		base = "session"
	}
	suffix := "-adhoc-" + compact
	maxBaseLen := explicitSessionNameMaxLen - len(suffix)
	if maxBaseLen < 1 {
		maxBaseLen = 1
	}
	if len(base) > maxBaseLen {
		base = base[:maxBaseLen]
	}
	return ValidateExplicitName(base + suffix)
}

// GenerateAdhocIdentity produces a stable, MCP-safe per-session identity for
// aliasless sessions that still need a concrete unique name for templating.
func GenerateAdhocIdentity(base string) (string, error) {
	token, err := GenerateSessionKey()
	if err != nil {
		return "", fmt.Errorf("generate adhoc identity: %w", err)
	}
	compact := strings.ReplaceAll(token, "-", "")
	if len(compact) > 10 {
		compact = compact[:10]
	}
	base = agent.SanitizeQualifiedNameForSession(strings.TrimSpace(base))
	if base == "" {
		base = "session"
	}
	return base + "-adhoc-" + compact, nil
}

// ValidateAlias validates a human-chosen session alias. Empty means
// "no alias".
func ValidateAlias(alias string) (string, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return "", nil
	}
	if len(alias) > explicitSessionNameMaxLen {
		return "", fmt.Errorf("%w: %q exceeds max length %d", ErrInvalidSessionAlias, alias, explicitSessionNameMaxLen)
	}
	if strings.HasPrefix(alias, autoSessionNamePrefix) {
		return "", fmt.Errorf("%w: %q uses reserved prefix %q", ErrInvalidSessionAlias, alias, autoSessionNamePrefix)
	}
	if alias == "human" {
		return "", fmt.Errorf("%w: %q is reserved", ErrInvalidSessionAlias, alias)
	}
	if sessionIDPattern.MatchString(alias) {
		return "", fmt.Errorf("%w: %q conflicts with session ID syntax", ErrInvalidSessionAlias, alias)
	}
	if !sessionAliasPattern.MatchString(alias) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSessionAlias, alias)
	}
	return alias, nil
}

// EnsureAliasAvailable reports whether alias can be assigned to a live
// session without colliding with another alias or runtime session name.
func EnsureAliasAvailable(store beads.Store, alias, selfID string) error {
	return ensureSessionAliasAvailable(store, nil, alias, selfID, "")
}

// EnsureAliasAvailableWithConfig extends alias reservation checks with
// configured named-session aliases so public targets cannot be squatted
// before their managed session bead exists.
func EnsureAliasAvailableWithConfig(store beads.Store, cfg *config.City, alias, selfID string) error {
	return ensureSessionAliasAvailable(store, cfg, alias, selfID, "")
}

// EnsureAliasAvailableWithConfigForOwner extends alias reservation checks
// with an explicit configured owner identity so callers creating a new
// managed session bead can reserve that alias before a bead ID exists.
func EnsureAliasAvailableWithConfigForOwner(store beads.Store, cfg *config.City, alias, selfID, selfOwner string) error {
	return ensureSessionAliasAvailable(store, cfg, alias, selfID, selfOwner)
}

// EnsureSessionNameAvailableWithConfig extends session-name reservation checks
// with configured named-session runtime names.
func EnsureSessionNameAvailableWithConfig(store beads.Store, cfg *config.City, name, selfID string) error {
	return ensureConfiguredSessionNameAvailable(store, cfg, name, selfID, "")
}

// EnsureSessionNameAvailableWithConfigForOwner extends session-name
// reservation checks with an explicit configured named-session owner.
func EnsureSessionNameAvailableWithConfigForOwner(store beads.Store, cfg *config.City, name, selfID, selfOwner string) error {
	return ensureConfiguredSessionNameAvailable(store, cfg, name, selfID, selfOwner)
}

func withSessionAliasReservationLock(alias string, fn func() error) error {
	return withSessionIdentifierReservationLock(alias, fn)
}

func withSessionIdentifierReservationLock(identifier string, fn func() error) error {
	if identifier == "" {
		return fn()
	}
	lock := acquireSessionIdentifierReservationLock(identifier)
	defer releaseSessionIdentifierReservationLock(identifier, lock)
	return fn()
}

func withSessionIdentifierReservationLocks(identifiers []string, fn func() error) error {
	identifiers = normalizeSessionIdentifiers(identifiers...)
	if len(identifiers) == 0 {
		return fn()
	}
	locks := make([]*sessionIdentifierReservationLockEntry, 0, len(identifiers))
	for _, identifier := range identifiers {
		locks = append(locks, acquireSessionIdentifierReservationLock(identifier))
	}
	defer func() {
		for i := len(identifiers) - 1; i >= 0; i-- {
			releaseSessionIdentifierReservationLock(identifiers[i], locks[i])
		}
	}()
	return fn()
}

func normalizeSessionIdentifiers(values ...string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func acquireSessionIdentifierReservationLock(identifier string) *sessionIdentifierReservationLockEntry {
	for {
		candidate := &sessionIdentifierReservationLockEntry{}
		stored, _ := sessionIdentifierReservationLocks.LoadOrStore(identifier, candidate)
		lock := stored.(*sessionIdentifierReservationLockEntry)
		lock.refs.Add(1)
		current, ok := sessionIdentifierReservationLocks.Load(identifier)
		if !ok || current != lock {
			lock.refs.Add(-1)
			continue
		}
		lock.mu.Lock()
		return lock
	}
}

func releaseSessionIdentifierReservationLock(identifier string, lock *sessionIdentifierReservationLockEntry) {
	lock.mu.Unlock()
	if lock.refs.Add(-1) == 0 {
		sessionIdentifierReservationLocks.CompareAndDelete(identifier, lock)
	}
}

// WithCitySessionNameLock serializes operations that reserve a session name
// within a city, preventing concurrent callers from claiming the same name.
func WithCitySessionNameLock(cityPath, name string, fn func() error) error {
	return withCitySessionIdentifierLock(cityPath, name, fn)
}

// WithCitySessionAliasLock serializes operations that reserve a session alias
// within a city, preventing concurrent callers from claiming the same alias.
func WithCitySessionAliasLock(cityPath, alias string, fn func() error) error {
	return withCitySessionIdentifierLock(cityPath, alias, fn)
}

// WithCitySessionIdentifierLocks serializes operations that reserve multiple
// identifiers within a city, acquiring deterministic lock order to prevent
// deadlocks across concurrent creators.
func WithCitySessionIdentifierLocks(cityPath string, identifiers []string, fn func() error) error {
	identifiers = normalizeSessionIdentifiers(identifiers...)
	if len(identifiers) == 0 {
		return fn()
	}
	var lockRecursive func(idx int) error
	lockRecursive = func(idx int) error {
		if idx >= len(identifiers) {
			return fn()
		}
		return withCitySessionIdentifierLock(cityPath, identifiers[idx], func() error {
			return lockRecursive(idx + 1)
		})
	}
	return lockRecursive(0)
}

func withCitySessionIdentifierLock(cityPath, identifier string, fn func() error) error {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return fn()
	}
	if strings.TrimSpace(cityPath) == "" {
		return withSessionIdentifierReservationLock(identifier, fn)
	}
	lockPath := filepath.Join(citylayout.SessionNameLocksDir(cityPath), sessionIdentifierLockFileName(identifier)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("creating session identifier lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening session identifier lock: %w", err)
	}
	defer f.Close() //nolint:errcheck // best-effort cleanup
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("locking session identifier %q: %w", identifier, err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck // best-effort unlock
	return fn()
}

func sessionIdentifierLockFileName(identifier string) string {
	sum := sha256.Sum256([]byte(identifier))
	return hex.EncodeToString(sum[:])
}

func ensureSessionNameAvailable(store beads.Store, name string) error {
	return ensureSessionNameAvailableForSelf(store, name, "")
}

func ensureSessionNameAvailableForSelf(store beads.Store, name, selfID string) error {
	return ensureSessionNameAvailableForSelfAndOwner(store, name, selfID, "")
}

func ensureSessionNameAvailableForSelfAndOwner(store beads.Store, name, selfID, selfOwner string) error {
	if name == "" {
		return nil
	}
	all, err := ExactMetadataSessionCandidates(store, true,
		map[string]string{"session_name": name},
		map[string]string{"alias": name},
		map[string]string{"agent_name": name},
		map[string]string{"template": name},
		map[string]string{"common_name": name},
	)
	if err != nil {
		return fmt.Errorf("listing sessions: %w", err)
	}
	for _, b := range all {
		if err := sessionNameConflictError(b, name, selfID, selfOwner); err != nil {
			return err
		}
	}
	return nil
}

func sessionNameConflictError(b beads.Bead, name, selfID, selfOwner string) error {
	if !IsSessionBeadOrRepairable(b) || b.ID == selfID {
		return nil
	}
	if err := sessionNameClaimConflict(b, name, selfOwner); err != nil {
		return err
	}
	if b.Status == "closed" {
		return nil
	}
	if err := sessionAliasNameConflict(b, name, selfOwner); err != nil {
		return err
	}
	return sessionIdentifierNameConflict(b, name, selfOwner)
}

func sessionNameClaimConflict(b beads.Bead, name, selfOwner string) error {
	if strings.TrimSpace(b.Metadata["session_name"]) != name {
		return nil
	}
	if continuityIneligibleConfiguredOwner(b, selfOwner) {
		return nil
	}
	if b.Status == "closed" && strings.TrimSpace(b.Metadata["configured_named_session"]) == "true" {
		return nil
	}
	return fmt.Errorf("%w: %q already belongs to %s", ErrSessionNameExists, name, b.ID)
}

func sessionAliasNameConflict(b beads.Bead, name, selfOwner string) error {
	if strings.TrimSpace(b.Metadata["alias"]) != name {
		return nil
	}
	if continuityIneligibleConfiguredOwner(b, selfOwner) {
		return nil
	}
	return fmt.Errorf("%w: %q conflicts with live alias on %s", ErrSessionNameExists, name, b.ID)
}

func sessionIdentifierNameConflict(b beads.Bead, name, selfOwner string) error {
	if !sessionNameConflictsWithExistingIdentifier(b, name) {
		return nil
	}
	if configuredOwnerCanReusePoolIdentifier(b, name, selfOwner) || continuityIneligibleConfiguredOwner(b, selfOwner) {
		return nil
	}
	return fmt.Errorf("%w: %q conflicts with existing identifier on %s", ErrSessionNameExists, name, b.ID)
}

func continuityIneligibleConfiguredOwner(b beads.Bead, selfOwner string) bool {
	if selfOwner == "" || strings.TrimSpace(b.Metadata["configured_named_identity"]) != selfOwner {
		return false
	}
	return !NamedSessionContinuityEligible(b)
}

func sessionNameConflictsWithExistingIdentifier(b beads.Bead, name string) bool {
	for _, field := range []string{
		b.Metadata["agent_name"],
		b.Metadata["template"],
		b.Metadata["common_name"],
	} {
		if field == "" {
			continue
		}
		if field == name {
			return true
		}
	}
	return false
}

func configuredOwnerCanReusePoolIdentifier(b beads.Bead, name, selfOwner string) bool {
	name = strings.TrimSpace(name)
	selfOwner = strings.TrimSpace(selfOwner)
	if name == "" || selfOwner == "" {
		return false
	}
	if name != selfOwner && !strings.HasSuffix(selfOwner, "/"+name) {
		return false
	}
	if strings.TrimSpace(b.Metadata["pool_managed"]) == "true" {
		return true
	}
	return strings.TrimSpace(b.Metadata["pool_slot"]) != ""
}

func configuredNamedSessionOwnerForBead(b beads.Bead, reserved string) string {
	reserved = strings.TrimSpace(reserved)
	if reserved == "" {
		return ""
	}
	if strings.TrimSpace(b.Metadata["configured_named_session"]) == "true" &&
		strings.TrimSpace(b.Metadata["configured_named_identity"]) == reserved {
		return reserved
	}
	return ""
}

func configuredNamedSessionOwnerForSessionName(cfg *config.City, b beads.Bead, reservedName string) string {
	if cfg == nil {
		return ""
	}
	identity := strings.TrimSpace(b.Metadata["configured_named_identity"])
	if identity == "" || strings.TrimSpace(b.Metadata["configured_named_session"]) != "true" {
		return ""
	}
	if config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, identity) != reservedName {
		return ""
	}
	return identity
}

func ensureConfiguredSessionNameAvailable(store beads.Store, cfg *config.City, name, selfID, selfOwner string) error {
	if err := ensureSessionNameAvailableForSelfAndOwner(store, name, selfID, selfOwner); err != nil &&
		!canReuseConfiguredSessionName(store, cfg, name, selfID, selfOwner, err) {
		return err
	}
	if cfg == nil || name == "" {
		return nil
	}
	selfOwner = resolveConfiguredSessionOwner(store, cfg, name, selfID, selfOwner)
	return configuredSessionNameReservationError(cfg, name, selfOwner)
}

func canReuseConfiguredSessionName(store beads.Store, cfg *config.City, name, selfID, selfOwner string, err error) bool {
	if !errors.Is(err, ErrSessionNameExists) || cfg == nil || selfOwner == "" {
		return false
	}
	if !isConfiguredNamedSessionRuntimeName(cfg, name, selfOwner) {
		return false
	}
	return noLiveSessionNameCollisions(store, name, selfID, selfOwner)
}

func resolveConfiguredSessionOwner(store beads.Store, cfg *config.City, name, selfID, selfOwner string) string {
	if selfOwner != "" || selfID == "" {
		return selfOwner
	}
	self, err := store.Get(selfID)
	if err != nil || !IsSessionBeadOrRepairable(self) {
		return selfOwner
	}
	return configuredNamedSessionOwnerForSessionName(cfg, self, name)
}

func configuredSessionNameReservationError(cfg *config.City, name, selfOwner string) error {
	for _, named := range cfg.NamedSessions {
		reserved := strings.TrimSpace(named.QualifiedName())
		if reserved == "" {
			continue
		}
		if config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, reserved) != name {
			continue
		}
		if selfOwner != "" && selfOwner == reserved {
			return nil
		}
		return fmt.Errorf("%w: %q reserved for configured named session %s", ErrSessionNameExists, name, reserved)
	}
	return nil
}

// isConfiguredNamedSessionRuntimeName reports whether name is the runtime
// session name for a configured named session with the given owner identity.
func isConfiguredNamedSessionRuntimeName(cfg *config.City, name, owner string) bool {
	for _, named := range cfg.NamedSessions {
		reserved := strings.TrimSpace(named.QualifiedName())
		if reserved == "" || reserved != owner {
			continue
		}
		if config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, reserved) == name {
			return true
		}
	}
	return false
}

// noLiveSessionNameCollisions reports whether no live bead conflicts with
// the given name via session_name, alias, alias_history, or identifier
// fields. This mirrors the full collision check in
// ensureSessionNameAvailableForSelf so the legacy-bypass path cannot
// suppress rejections from live alias or identifier collisions.
func noLiveSessionNameCollisions(store beads.Store, name, selfID, selfOwner string) bool {
	all, err := ExactMetadataSessionCandidates(store, true,
		map[string]string{"session_name": name},
		map[string]string{"alias": name},
		map[string]string{"agent_name": name},
		map[string]string{"template": name},
		map[string]string{"common_name": name},
	)
	if err != nil {
		return false
	}
	for _, b := range all {
		if !IsSessionBeadOrRepairable(b) || b.ID == selfID {
			continue
		}
		if b.Status == "closed" {
			continue
		}
		if liveSessionNameCollision(b, name, selfOwner) {
			return false
		}
	}
	return true
}

func liveSessionNameCollision(b beads.Bead, name, selfOwner string) bool {
	// A live bead holding the name as session_name or alias blocks.
	if strings.TrimSpace(b.Metadata["session_name"]) == name || strings.TrimSpace(b.Metadata["alias"]) == name {
		return true
	}
	// Historical aliases are compatibility-only input and do not reserve
	// namespace for new session-name claims. Live identifier collisions block,
	// except when the configured owner may reuse a pool identifier.
	return sessionNameConflictsWithExistingIdentifier(b, name) && !configuredOwnerCanReusePoolIdentifier(b, name, selfOwner)
}

func ensureSessionAliasAvailable(store beads.Store, cfg *config.City, alias, selfID, selfOwner string) error {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return nil
	}
	selfBead, hasSelfBead := configuredAliasSelfBead(store, cfg, selfID)
	all, err := ExactMetadataSessionCandidates(store, false,
		map[string]string{"session_name": alias},
		map[string]string{"alias": alias},
		map[string]string{"agent_name": alias},
	)
	if err != nil {
		return fmt.Errorf("listing sessions: %w", err)
	}
	for _, b := range all {
		if err := sessionAliasCollisionError(b, alias, selfID, selfOwner); err != nil {
			return err
		}
	}
	if selfOwner == "" && hasSelfBead {
		selfOwner = configuredNamedSessionOwnerForBead(selfBead, alias)
	}
	return configuredAliasReservationError(cfg, alias, selfOwner)
}

func configuredAliasSelfBead(store beads.Store, cfg *config.City, selfID string) (beads.Bead, bool) {
	if cfg == nil || selfID == "" {
		return beads.Bead{}, false
	}
	self, err := store.Get(selfID)
	if err != nil || !IsSessionBeadOrRepairable(self) {
		return beads.Bead{}, false
	}
	return self, true
}

func sessionAliasCollisionError(b beads.Bead, alias, selfID, selfOwner string) error {
	if !IsSessionBeadOrRepairable(b) || b.ID == selfID || b.Status == "closed" {
		return nil
	}
	if strings.TrimSpace(b.Metadata["session_name"]) == alias {
		return fmt.Errorf("%w: %q conflicts with session name on %s", ErrSessionAliasExists, alias, b.ID)
	}
	if strings.TrimSpace(b.Metadata["alias"]) == alias {
		return fmt.Errorf("%w: %q already belongs to %s", ErrSessionAliasExists, alias, b.ID)
	}
	if strings.TrimSpace(b.Metadata["agent_name"]) != alias || (selfOwner != "" && selfOwner == alias) {
		return nil
	}
	return fmt.Errorf("%w: %q conflicts with concrete session identity on %s", ErrSessionAliasExists, alias, b.ID)
}

func configuredAliasReservationError(cfg *config.City, alias, selfOwner string) error {
	if cfg == nil {
		return nil
	}
	for _, named := range cfg.NamedSessions {
		reserved := strings.TrimSpace(named.QualifiedName())
		if reserved == "" || reserved != alias {
			continue
		}
		if selfOwner != "" && selfOwner == reserved {
			return nil
		}
		return fmt.Errorf("%w: %q reserved for configured named session %s", ErrSessionAliasExists, alias, reserved)
	}
	return nil
}
