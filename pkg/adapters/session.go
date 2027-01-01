package adapters

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

// These adapters preserve each product's existing callers and public evidence.
// File format, hash domains and locking are implemented only by the leaf.
func sessionStorePath(configured, provider, workspace string) string {
	return providersession.Path(configured, provider, workspace)
}
func sessionStoreKey(provider, workspace, sessionKey string) string {
	return providersession.Key(provider, workspace, sessionKey)
}
func sessionKeyHash(provider, workspace, sessionKey string) string {
	return providersession.KeyHash(provider, workspace, sessionKey)
}

func storedSessions(config ProviderConfig, provider, workspace string) providersession.File {
	if config.sandbox != nil {
		return config.sandbox.StoredConversation()
	}
	return providersession.File{Path: sessionStorePath(config.SessionStore, provider, workspace)}
}

func lockSession(ctx context.Context, provider, workspace, sessionKey string) (release func(), err error) {
	return providersession.LockContext(ctx, provider, workspace, sessionKey)
}

// The product binds the persisted cursor to the selected private session before
// invoking shared filtering. A different/legacy session must replay all history.
func runWithSessionHistory(run RunContext, remembered providersession.Record) RunContext {
	run.SkillPackagesAlreadyLoaded = remembered.SessionID != ""
	if remembered.SessionID == "" || run.Conversation == nil {
		return run
	}
	conversation := *run.Conversation
	conversation.HistoryBeforeCurrent = providersession.UnseenHistory(run.Conversation.HistoryBeforeCurrent, remembered.HistorySeen)
	run.Conversation = &conversation
	return run
}

func loadSessionForClientMode(
	stored providersession.File,
	provider,
	workspace,
	sessionKey,
	clientMode string,
) (remembered providersession.Record, modeChanged bool, err error) {
	store, err := stored.Load()
	if err != nil {
		return providersession.Record{}, false, err
	}
	record, ok := store.Sessions[sessionStoreKey(provider, workspace, sessionKey)]
	if !ok {
		return providersession.Record{ClientModeGeneration: 1}, false, nil
	}
	generation := record.ClientModeGeneration
	if generation == 0 {
		generation = 1
	}
	storedMode := strings.TrimSpace(record.ClientMode)
	if storedMode == "" {
		storedMode = "standard"
	}
	if storedMode != clientMode {
		return providersession.Record{ClientModeGeneration: generation + 1}, true, nil
	}
	record.SessionID, record.ClientModeGeneration = strings.TrimSpace(record.SessionID), generation
	return record, false, nil
}

func saveSessionForClientMode(
	stored providersession.File,
	provider,
	workspace,
	sessionKey,
	sessionID,
	clientMode string,
	generation uint64,
	runs ...RunContext,
) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	if generation == 0 {
		generation = 1
	}
	return stored.Update(func(store *providersession.Store) bool {
		key := sessionStoreKey(provider, workspace, sessionKey)
		previous := store.Sessions[key]
		record := providersession.Record{
			SessionID: sessionID, SessionKeyHash: key[:24], Workspace: filepath.Clean(workspace),
			ClientMode: strings.TrimSpace(clientMode), ClientModeGeneration: generation,
			UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		if previous.SessionID == sessionID {
			record.HistorySeen = previous.HistorySeen
		}
		for _, run := range runs {
			if run.Conversation != nil {
				record.HistorySeen = providersession.RememberHistory(record.HistorySeen, run.Conversation.HistoryBeforeCurrent, 512)
			}
		}
		store.Sessions[key] = record
		return true
	})
}

func providerSessionClientMode(config ProviderConfig) string {
	if config.sandbox != nil {
		return delegationSessionMode(config, "host-auth-tools-v1")
	}
	return delegationSessionMode(config, "standard")
}

// Provider reuse requires the Core-owned caller and current conversation. The
// platform conversation key alone is caller-chosen, not globally owner-unique.
// Missing authority keeps ordinary one-shot execution available without reading
// or writing a private-session mapping.
func providerSessionScope(provider string, config ProviderConfig, run RunContext) (namespace, key string) {
	namespace = provider
	if config.sandbox != nil {
		// prepareIsolatedSession already binds the workspace/store to Core,
		// principal, Agent and conversation. Preserve those existing mappings.
		return namespace, conversationSessionKey(run)
	}
	// A separate provider hash domain cannot alias any legacy caller-chosen
	// conversation key. The physical store path and legacy records stay intact.
	namespace += "/principal-v1"
	if run.Authority == nil || strings.TrimSpace(run.Authority.PrincipalScopeID) == "" ||
		strings.TrimSpace(run.AgentID) == "" || run.RunID == "" || run.Conversation == nil ||
		run.Conversation.Source != "core" || run.Conversation.CurrentRunID != run.RunID ||
		strings.TrimSpace(run.Conversation.SessionKey) == "" {
		return namespace, ""
	}
	key = sessionsandbox.Scope("provider-principal-v1", run.AgentID,
		run.Authority.PrincipalScopeID, conversationSessionKey(run))
	return namespace, key
}

func deleteSessionID(stored providersession.File, provider, workspace, sessionKey string) error {
	return stored.Update(func(store *providersession.Store) bool {
		key := sessionStoreKey(provider, workspace, sessionKey)
		if _, ok := store.Sessions[key]; !ok {
			return false
		}
		delete(store.Sessions, key)
		return true
	})
}

func conversationSessionKey(run RunContext) string {
	if run.Conversation != nil {
		for _, value := range []string{run.Conversation.SessionKey, run.Conversation.RootContextID, run.Conversation.ProtocolContextID, run.Conversation.ID} {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

// The documented event schemas expose human-readable failure messages, not a
// portable session-not-found code. Inspect the known structured error fields
// first; keep this narrowly scoped English diagnostic fallback with LC_ALL=C.
// Never classify arbitrary tool results or every failed turn as a missing session.
func missingProviderSession(diagnostic string) bool {
	lower := strings.ToLower(diagnostic)
	for _, fragment := range []string{"session not found", "unknown session", "no conversation found", "invalid session id", "no rollout found", "thread not found"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

func sessionPersistenceError(provider string, err error) error {
	return fmt.Errorf("persist %s session: %w", provider, err)
}
