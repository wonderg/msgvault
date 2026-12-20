package store

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

func policyFactFixture(t *testing.T) (*Store, int64, int64, int64, personfacts.ProposedClaim) {
	t.Helper()
	return policyFactFixtureFor(t, AttributeSlugPrimaryChannel, `"chat"`, nil)
}

// policyFactFixtureFor projects one fact for the target from a Full room's
// message. A non-nil policy replaces the default generation policy.
func policyFactFixtureFor(t *testing.T, slug, value string, policy *personfacts.PolicyContext) (*Store, int64, int64, int64, personfacts.ProposedClaim) {
	t.Helper()
	s, person, _ := newPersonFactProjectionStore(t)
	pid, err := s.EnsureParticipant("policy@example.test", "Policy Person", "example.test")
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO person_participants(person_id,participant_id) VALUES(?,?)`, person, pid)
	require.NoError(t, err)
	source, err := s.GetOrCreateSource("slack", "policy-facts")
	require.NoError(t, err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "policy-room", "Policy Room")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "policy-room", conversationpolicy.Full))
	id, err := s.UpsertMessage(&Message{SourceID: source.ID, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: pid, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I prefer chat for project discussions.")
	require.NoError(t, err)
	seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
	require.NoError(t, err)
	require.Len(t, seeds, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
	require.NoError(t, err)
	alignment, err := (PersonSweepEvidenceAligner{Store: s}).Align(t.Context(), evidence)
	require.NoError(t, err)
	require.True(t, alignment.Accepted, "%+v", alignment.Failure)
	claim := personFactProjectionClaim(person, projectionTargetBySlug(t, s, slug), value, "policy")
	claim.Evidence = []personfacts.EvidenceInput{evidence}
	input := personFactProjectionInput(person, "policy-initial", []personfacts.ProposedClaim{claim}, nil)
	input.ResolvedAt = time.Now().UTC()
	if policy != nil {
		input.Policy = *policy
	}
	result, err := s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
	require.NoError(t, err)
	require.NotEmpty(t, result.Projections)
	return s, person, source.ID, id, claim
}
func policyFactValues(t *testing.T, s *Store, person int64) []PersonAttributeValue {
	t.Helper()
	values, err := s.ListPersonAttributeValuesContext(t.Context(), person, PersonAttributeQuery{DefinitionSlug: AttributeSlugPrimaryChannel})
	require.NoError(t, err)
	return values
}
func TestConversationPolicyPeopleMixedEvidenceRetraction(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	requirements.NotEmpty(policyFactValues(t, s, person))
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Empty(policyFactValues(t, s, person))
}

func TestConversationPolicyPeopleMessageMovedToColdRoom(t *testing.T) {
	s, person, source, message, _ := policyFactFixture(t)
	room, err := s.EnsureConversation(t.Context(), source, "cold-room", "Cold Room")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-room", conversationpolicy.Cold))
	var sender int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	_, err = s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
	full, err := s.EnsureConversation(t.Context(), source, "policy-room", "Policy Room")
	require.NoError(t, err)
	_, err = s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: full, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Len(t, policyFactValues(t, s, person), 1)
}
func TestConversationPolicyPeopleMessageMoveFencesEnrichmentAndFindsEvidenceByIndex(t *testing.T) {
	s, person, source, message, _ := policyFactFixture(t)
	room, err := s.EnsureConversation(t.Context(), source, "cold-room", "Cold Room")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-room", conversationpolicy.Cold))
	_, err = s.db.Exec(`INSERT INTO person_tracking(person_id) VALUES (?) ON CONFLICT DO NOTHING`, person)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO provider_consents(purpose,id,fingerprint,granted_by) VALUES (?,1,?,'test')`,
		string(ConsentPersonEnrichment), strings.Repeat("a", 64))
	require.NoError(t, err)
	var cited sql.NullInt64
	require.NoError(t, s.db.QueryRow(`SELECT cited_message_id FROM person_fact_evidence WHERE person_id=?`, person).Scan(&cited))
	assert.Equal(t, message, cited.Int64)
	var before int64
	require.NoError(t, s.db.QueryRow(`SELECT revision FROM persons WHERE id=?`, person).Scan(&before))
	var sender int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	_, err = s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	require.NoError(t, err)
	var after int64
	require.NoError(t, s.db.QueryRow(`SELECT revision FROM persons WHERE id=?`, person).Scan(&after))
	assert.Greater(t, after, before)
}

func TestConversationPolicyPeopleMoveBetweenColdRoomsLeavesPeopleAlone(t *testing.T) {
	s, person, source, message, _ := policyFactFixture(t)
	first, err := s.EnsureConversation(t.Context(), source, "cold-one", "Cold One")
	require.NoError(t, err)
	second, err := s.EnsureConversation(t.Context(), source, "cold-two", "Cold Two")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-one", conversationpolicy.Cold))
	require.NoError(t, setPolicyTier(t, s, source, "cold-two", conversationpolicy.Cold))
	var sender int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	move := func(room int64) {
		_, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
		require.NoError(t, err)
	}
	move(first)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	_, err = s.db.Exec(`INSERT INTO person_tracking(person_id) VALUES (?) ON CONFLICT DO NOTHING`, person)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO provider_consents(purpose,id,fingerprint,granted_by) VALUES (?,1,?,'test')`,
		string(ConsentPersonEnrichment), strings.Repeat("a", 64))
	require.NoError(t, err)
	var revision, policy int64
	read := func() {
		require.NoError(t, s.db.QueryRow(`SELECT revision FROM persons WHERE id=?`, person).Scan(&revision))
		require.NoError(t, s.db.QueryRow(`SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key=?`, conversationPolicyRevisionKey).Scan(&policy))
	}
	read()
	beforeRevision, beforePolicy := revision, policy
	move(second)
	read()
	assert.Equal(t, beforeRevision, revision)
	assert.Equal(t, beforePolicy, policy)
	var queued int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_policy_people_refresh`).Scan(&queued))
	assert.Zero(t, queued)
}

func TestConversationPolicyPeopleMovedGroupEvidenceOfNonParticipant(t *testing.T) {
	s, person, source, message, _ := policyFactFixture(t)
	// The person supports the fact as a member of the Full room, not as the
	// message's sender or recipient, so the cold room's roster never names them.
	var personParticipant int64
	require.NoError(t, s.db.QueryRow(`SELECT participant_id FROM person_participants WHERE person_id=?`, person).Scan(&personParticipant))
	var full int64
	require.NoError(t, s.db.QueryRow(`SELECT conversation_id FROM messages WHERE id=?`, message).Scan(&full))
	_, err := s.db.Exec(`INSERT INTO conversation_participants(conversation_id,participant_id,role) VALUES (?,?,'member')`, full, personParticipant)
	require.NoError(t, err)
	other, err := s.EnsureParticipant("other@example.test", "Other", "example.test")
	require.NoError(t, err)
	cold, err := s.EnsureConversation(t.Context(), source, "cold-room", "Cold Room")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-room", conversationpolicy.Cold))
	_, err = s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: cold, MessageType: "chat", SenderID: sql.NullInt64{Int64: other, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestConversationPolicyPeopleMoveColdThenColdBeforeRefresh(t *testing.T) {
	s, person, source, message, _ := policyFactFixture(t)
	first, err := s.EnsureConversation(t.Context(), source, "cold-one", "Cold One")
	require.NoError(t, err)
	second, err := s.EnsureConversation(t.Context(), source, "cold-two", "Cold Two")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-one", conversationpolicy.Cold))
	require.NoError(t, setPolicyTier(t, s, source, "cold-two", conversationpolicy.Cold))
	var sender int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	for _, room := range []int64{first, second} {
		_, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
		require.NoError(t, err)
	}
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestConversationPolicyPeopleMoveToFullWakesCleanup(t *testing.T) {
	s, _, source, message, _ := policyFactFixture(t)
	cold, err := s.EnsureConversation(t.Context(), source, "cold-room", "Cold Room")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-room", conversationpolicy.Cold))
	var sender, full int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id, conversation_id FROM messages WHERE id=?`, message).Scan(&sender, &full))
	move := func(room int64) {
		_, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
		require.NoError(t, err)
	}
	move(cold)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	target, _, err := s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	_, err = s.AcknowledgeConversationPolicyCleanup(t.Context(), target)
	require.NoError(t, err)
	move(full)
	_, pending, err := s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	assert.True(t, pending)
}

func TestConversationPolicyPeopleMovedAgainDuringRefreshStaysQueued(t *testing.T) {
	s, _, source, message, _ := policyFactFixture(t)
	if s.IsPostgreSQL() {
		t.Skip("the interleaving is simulated with a SQLite trigger")
	}
	first, err := s.EnsureConversation(t.Context(), source, "cold-one", "Cold One")
	require.NoError(t, err)
	second, err := s.EnsureConversation(t.Context(), source, "cold-two", "Cold Two")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source, "cold-one", conversationpolicy.Cold))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source, "cold-two", conversationpolicy.Cold))
	var sender int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	_, err = s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: first, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	require.NoError(t, err)
	// The message moves again after the drain read its room and before it
	// finished rebuilding the people.
	_, err = s.db.Exec(fmt.Sprintf(`CREATE TRIGGER move_during_refresh AFTER INSERT ON person_fact_generations
		BEGIN UPDATE messages SET conversation_id=%d WHERE id=%d; END`, second, message))
	require.NoError(t, err)
	_, err = s.db.Exec(`DELETE FROM conversation_policy_people_refresh`)
	require.NoError(t, err)
	var before int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_policy_people_refresh_messages WHERE message_id=?`, message).Scan(&before))
	require.Equal(t, 1, before)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	var room int64
	require.NoError(t, s.db.QueryRow(`SELECT conversation_id FROM messages WHERE id=?`, message).Scan(&room))
	require.Equal(t, second, room, "trigger did not fire")
	var queued int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_policy_people_refresh_messages WHERE message_id=?`, message).Scan(&queued))
	assert.Equal(t, 1, queued)
}

func TestConversationPolicyPeopleQueuedMessageMovedAgainWakesCleanup(t *testing.T) {
	s, _, source, message, _ := policyFactFixture(t)
	first, err := s.EnsureConversation(t.Context(), source, "cold-one", "Cold One")
	require.NoError(t, err)
	second, err := s.EnsureConversation(t.Context(), source, "cold-two", "Cold Two")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-one", conversationpolicy.Cold))
	require.NoError(t, setPolicyTier(t, s, source, "cold-two", conversationpolicy.Cold))
	var sender int64
	require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	move := func(room int64) {
		_, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
		require.NoError(t, err)
	}
	move(first)
	target, _, err := s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	_, err = s.AcknowledgeConversationPolicyCleanup(t.Context(), target)
	require.NoError(t, err)
	move(second)
	_, pending, err := s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	assert.True(t, pending)
}

func TestConversationPolicyPeopleSourceMergeIntoColdRoom(t *testing.T) {
	s, person, source, _, _ := policyFactFixture(t)
	s.db.SetMaxOpenConns(2) // MergeSources retains its grouped execution-lease baseline.
	// Beeper rooms with the same provider ID merge into one destination room.
	const shared = "!shared:example.test"
	_, err := s.db.Exec(`UPDATE sources SET source_type='beeper' WHERE id=?`, source)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE conversations SET source_conversation_id=? WHERE source_id=?`, shared, source)
	require.NoError(t, err)
	into, err := s.GetOrCreateSource("beeper", "policy-destination")
	require.NoError(t, err)
	_, err = s.EnsureConversation(t.Context(), into.ID, shared, "Shared Room")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), into.ID, shared, conversationpolicy.Cold))
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	require.Len(t, policyFactValues(t, s, person), 1)
	authorizePersonEnrichment(t, s, person)
	var before, after int64
	require.NoError(t, s.db.QueryRow(`SELECT revision FROM persons WHERE id=?`, person).Scan(&before))
	_, err = s.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: source, IntoSourceID: into.ID})
	require.NoError(t, err)
	// A pending enrichment lookup built from the old room must not publish.
	require.NoError(t, s.db.QueryRow(`SELECT revision FROM persons WHERE id=?`, person).Scan(&after))
	assert.Greater(t, after, before)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
}

func authorizePersonEnrichment(t *testing.T, s *Store, person int64) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO person_tracking(person_id) VALUES (?) ON CONFLICT DO NOTHING`, person)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO provider_consents(purpose,id,fingerprint,granted_by) VALUES (?,1,?,'test')`,
		string(ConsentPersonEnrichment), strings.Repeat("a", 64))
	require.NoError(t, err)
}

func TestConversationPolicyPeopleChainedSourceMergeIntoColdRoom(t *testing.T) {
	s, person, a, _, _ := policyFactFixture(t)
	s.db.SetMaxOpenConns(2) // MergeSources retains its grouped execution-lease baseline.
	const shared = "!shared:example.test"
	_, err := s.db.Exec(`UPDATE sources SET source_type='beeper' WHERE id=?`, a)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE conversations SET source_conversation_id=? WHERE source_id=?`, shared, a)
	require.NoError(t, err)
	var rooms [2]int64
	for i, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
		source, err := s.GetOrCreateSource("beeper", fmt.Sprintf("policy-destination-%d", i))
		require.NoError(t, err)
		rooms[i] = source.ID
		_, err = s.EnsureConversation(t.Context(), source.ID, shared, "Shared Room")
		require.NoError(t, err)
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, shared, tier))
	}
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	// A merges into B, whose room is Full, so the fact stays. B then merges
	// into C, whose room is Cold, and carries A's messages along.
	_, err = s.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: a, IntoSourceID: rooms[0]})
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	require.Len(t, policyFactValues(t, s, person), 1)
	_, err = s.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: rooms[0], IntoSourceID: rooms[1]})
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestConversationPolicyPeopleIntermediateSourceEvidenceAfterChainedMerge(t *testing.T) {
	s, person, a, _, _ := policyFactFixture(t)
	s.db.SetMaxOpenConns(2) // MergeSources retains its grouped execution-lease baseline.
	const shared = "!shared:example.test"
	_, err := s.db.Exec(`UPDATE sources SET source_type='beeper' WHERE id=?`, a)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE conversations SET source_conversation_id=? WHERE source_id=?`, shared, a)
	require.NoError(t, err)
	var sources [2]int64
	for i, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
		source, err := s.GetOrCreateSource("beeper", fmt.Sprintf("policy-destination-%d", i))
		require.NoError(t, err)
		sources[i] = source.ID
		_, err = s.EnsureConversation(t.Context(), source.ID, shared, "Shared Room")
		require.NoError(t, err)
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, shared, tier))
	}
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	_, err = s.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: a, IntoSourceID: sources[0]})
	require.NoError(t, err)
	// Evidence recorded while the message lived in the intermediate source cites
	// that source, which is neither its original nor its final one.
	var id int64
	var ref string
	require.NoError(t, s.db.QueryRow(`SELECT id, source_ref FROM person_fact_evidence WHERE person_id=?`, person).Scan(&id, &ref))
	decoded, err := peoplesweep.DecodePersonSweepEvidenceRef(ref)
	require.NoError(t, err)
	decoded.SourceID = sources[0]
	ref, err = peoplesweep.EncodePersonSweepEvidenceRef(decoded)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE person_fact_evidence SET source_ref=? WHERE id=?`, ref, id)
	require.NoError(t, err)
	_, err = s.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: sources[0], IntoSourceID: sources[1]})
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestUpgradeBootstrapsRoomPolicyBeforeQueueingMovedMessages(t *testing.T) {
	s, person, _, message, _ := policyFactFixture(t)
	// An archive from before room policy has no policy rows and has not run
	// either migration. Its Full room must not look cold to the second.
	_, err := s.db.Exec(`DELETE FROM conversation_policy`)
	require.NoError(t, err)
	_, err = s.db.Exec(`DELETE FROM conversation_policy_people_refresh_messages`)
	require.NoError(t, err)
	_, err = s.db.Exec(`DELETE FROM applied_migrations WHERE name IN (?, ?)`,
		migrationConversationPolicyBootstrap, migrationPersonFactEvidenceCitedMessage)
	require.NoError(t, err)
	require.NoError(t, s.InitSchemaContext(t.Context()))
	var queued int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_policy_people_refresh_messages WHERE message_id=?`, message).Scan(&queued))
	assert.Zero(t, queued)
	assert.Len(t, policyFactValues(t, s, person), 1)
}

func TestBackfillQueuesPeopleOfMessagesMovedBeforeUpgrade(t *testing.T) {
	s, person, source, message, _ := policyFactFixture(t)
	cold, err := s.EnsureConversation(t.Context(), source, "cold-room", "Cold Room")
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "cold-room", conversationpolicy.Cold))
	// A move made before upgrade left no refresh behind.
	_, err = s.db.Exec(`UPDATE messages SET conversation_id=? WHERE id=?`, cold, message)
	require.NoError(t, err)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	require.Len(t, policyFactValues(t, s, person), 1)
	target, _, err := s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	_, err = s.AcknowledgeConversationPolicyCleanup(t.Context(), target)
	require.NoError(t, err)
	_, pending, err := s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	require.False(t, pending)
	require.NoError(t, s.backfillPersonFactEvidenceCitedMessage(t.Context()))
	_, pending, err = s.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	assert.True(t, pending)
	require.NoError(t, s.RefreshConversationPolicyPeopleContext(t.Context()))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestBackfillPersonFactEvidenceCitedMessage(t *testing.T) {
	s, person, _, message, _ := policyFactFixture(t)
	_, err := s.db.Exec(`UPDATE person_fact_evidence SET cited_message_id=NULL`)
	require.NoError(t, err)
	require.NoError(t, s.backfillPersonFactEvidenceCitedMessage(t.Context()))
	var cited int64
	require.NoError(t, s.db.QueryRow(`SELECT cited_message_id FROM person_fact_evidence WHERE person_id=?`, person).Scan(&cited))
	assert.Equal(t, message, cited)
}

func TestConversationPolicyPeoplePromotionReplaysEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Empty(policyFactValues(t, s, person))
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	assertions.Len(policyFactValues(t, s, person), 1)
}
func TestConversationPolicyPromotionDoesNotResurrectDeletedEvidence(t *testing.T) {
	for _, reason := range []personfacts.EvidenceStatusReason{personfacts.EvidenceStatusSourceDeleted, personfacts.EvidenceStatusSourceEdited, personfacts.EvidenceStatusScopeUnlinked, personfacts.EvidenceStatusIdentityReassigned} {
		t.Run(string(reason), func(t *testing.T) {
			requirements := require.New(t)

			s, person, source, _, _ := policyFactFixture(t)
			requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
			evidence, err := s.ListPersonFactEvidenceContext(t.Context(), person, personfacts.EvidenceFilter{})
			requirements.NoError(err)
			requirements.Len(evidence, 1)
			input := personFactProjectionInput(person, "withdrawal", nil, []personfacts.EvidenceStatusChange{{EvidenceKey: evidence[0].Key, SourceVersion: evidence[0].Input.SourceVersion, Reason: reason, Supported: false}})
			input.ResolvedAt = time.Now().UTC()
			_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
			requirements.NoError(err)
			requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
			assert.Empty(t, policyFactValues(t, s, person))
		})
	}
}
func TestConversationPolicyReimportCannotReactivateColdEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	evidence, err := s.ListPersonFactEvidenceContext(t.Context(), person, personfacts.EvidenceFilter{})
	requirements.NoError(err)
	requirements.Len(evidence, 1)
	before, err := s.LoadPersonSemanticDocumentContext(t.Context(), person)
	requirements.NoError(err)
	input := personFactProjectionInput(person, "reimport", nil, []personfacts.EvidenceStatusChange{{EvidenceKey: evidence[0].Key, SourceVersion: evidence[0].Input.SourceVersion, Reason: personfacts.EvidenceStatusSourceReimported, Supported: true}})
	input.ResolvedAt = time.Now().UTC()
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
	requirements.NoError(err)
	assertions.Empty(policyFactValues(t, s, person))
	after, err := s.LoadPersonSemanticDocumentContext(t.Context(), person)
	requirements.NoError(err)
	assertions.Equal(before.Revision, after.Revision, "ineligible reimport does not change eligible person inputs")
	counts := personFactProjectionCounts(t, s)
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Equal(counts, personFactProjectionCounts(t, s), "replayed generation and unchanged tier append no events")
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	assertions.Len(policyFactValues(t, s, person), 1)
}

func TestConversationPolicyPeoplePreservesContactsAndManualDecisions(t *testing.T) {
	s, person, source, _, claim := policyFactFixture(t)
	independent := personFactProjectionClaim(person, claim.Target, `"chat"`, "independent-public-contact")
	input := personFactProjectionInput(person, "independent", []personfacts.ProposedClaim{independent}, nil)
	input.ResolvedAt = time.Now().UTC()
	_, err := s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assert.Len(t, policyFactValues(t, s, person), 1)
}

func TestConversationPolicyPeoplePreservesPinnedDecision(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, claim := policyFactFixture(t)
	_, err := s.SetPersonFactPinContext(t.Context(), person, personfacts.TargetRef{Kind: claim.Target.Kind, Key: claim.Target.Key, Revision: claim.Target.Revision}, true, "synthetic-user")
	requirements.NoError(err)
	before, err := s.ListPersonFactPinsContext(t.Context(), person)
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Len(policyFactValues(t, s, person), 1)
	after, err := s.ListPersonFactPinsContext(t.Context(), person)
	requirements.NoError(err)
	assertions.Equal(before, after)
}

func TestConversationPolicyPeopleUntrackedProjectionRetracts(t *testing.T) {
	s, person, source, _, _ := policyFactFixture(t)
	_, err := s.SetPersonTrackingContext(t.Context(), person, false)
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestConversationPolicyPeoplePreservesIndependentFullEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, message, claim := policyFactFixture(t)
	room, err := s.EnsureConversation(t.Context(), source, "independent-full", "Independent Full")
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "independent-full", conversationpolicy.Full))
	var sender int64
	requirements.NoError(s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	id, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "independent-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
	requirements.NoError(err)
	_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I prefer chat independently.")
	requirements.NoError(err)
	seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
	requirements.NoError(err)
	requirements.Len(seeds, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
	requirements.NoError(err)
	claim.Evidence = []personfacts.EvidenceInput{evidence}
	input := personFactProjectionInput(person, "independent-full", []personfacts.ProposedClaim{claim}, nil)
	input.ResolvedAt = time.Now().UTC()
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Len(policyFactValues(t, s, person), 1)
	requirements.NoError(setPolicyTier(t, s, source, "independent-full", conversationpolicy.Cold))
	assertions.Empty(policyFactValues(t, s, person))
}

// A sensitive fact keeps its run's permission when its room changes tier.
// The ledger does not store that permission, so the rebuild recovers it from
// the sweep profile; without it the Cold room's value would stay projected.
func TestConversationPolicyPeopleSensitiveFactFollowsTier(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	fingerprint := strings.Repeat("c", 64)
	s, person, source, _, _ := policyFactFixtureFor(t, AttributeSlugReligion, `"Buddhist"`,
		&personfacts.PolicyContext{AllowSensitive: true, ProviderPolicyFingerprint: fingerprint})
	_, err := s.db.Exec(`INSERT INTO person_inference_profiles (fingerprint, provider_kind, endpoint, model, api_key_env,
		retention_posture, training_posture, allowed_sources, source_since, allow_sensitive, policy_json)
		VALUES (?, 'openai_chat', 'https://api.example.test/v1', 'model', 'TEST_KEY', 'zero_retention', 'no_training', '[]', '2025-01-01', TRUE, '{}')`, fingerprint)
	requirements.NoError(err)
	values := func() []PersonAttributeValue {
		t.Helper()
		current, err := s.ListPersonAttributeValuesContext(t.Context(), person, PersonAttributeQuery{DefinitionSlug: AttributeSlugReligion})
		requirements.NoError(err)
		return current
	}
	requirements.NotEmpty(values())
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Empty(values(), "the Cold room's sensitive value is withdrawn")
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	assertions.NotEmpty(values(), "promotion restores the permitted value")
}

// setPolicyTier changes a room's tier and runs the people rebuild that the
// post-commit policy cleanup runs after a tier change.
func setPolicyTier(t *testing.T, s *Store, source int64, key string, tier conversationpolicy.Tier) error {
	t.Helper()
	if err := s.SetConversationPolicyOverride(t.Context(), source, key, tier); err != nil {
		return err
	}
	return s.RefreshConversationPolicyPeopleContext(t.Context())
}
