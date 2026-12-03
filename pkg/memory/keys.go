package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// hashParts computes a deterministic SHA-256 hex digest over length-prefixed parts
// so arbitrary delimiters in scope, keys, or IDs can never collide.
func hashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CollectionName returns the deterministic index collection name for (scope, kind).
// Scope is hashed so namespace isolation is enforced at the collection level without
// exposing raw scope strings or allowing delimiter collisions.
func CollectionName(scope, kind string) string {
	return fmt.Sprintf("mem:%s:%s", kind, hashParts(scope))
}

// FactRecordID returns the deterministic global composite record ID for a curated fact.
func FactRecordID(scope, key string) string {
	return "fact:" + hashParts(scope, KindFact, key)
}

// ChatRecordID returns the deterministic global composite record ID for a chat message.
func ChatRecordID(scope, threadID, messageID string) string {
	return "chat:" + hashParts(scope, KindChat, threadID, messageID)
}

// ChatChunkRecordID returns the deterministic record ID for a chunk of a chat message.
// Chunk 0 uses the parent ChatRecordID directly so single-chunk messages have a single ID.
func ChatChunkRecordID(scope, threadID, messageID string, chunkIndex int) string {
	parent := ChatRecordID(scope, threadID, messageID)
	if chunkIndex <= 0 {
		return parent
	}
	return fmt.Sprintf("%s:c%d", parent, chunkIndex)
}
