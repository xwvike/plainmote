package store

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

// The separator is outside the legacy base64url alphabet. Bind the known
// identity as authenticated data instead of transmitting three more UUIDs.
const checkpointPrefix = "v2."

func (cp checkpoint) binding() []byte {
	return []byte("plainmote:ack:v2:" + cp.Grant + ":" + cp.Instance + ":" + cp.ID)
}

func (c *tokenCipher) sealCheckpoint(cp checkpoint) (string, error) {
	generation, err := uuid.Parse(cp.Generation)
	if err != nil {
		return "", err
	}
	// Current generation, two byte positions, then the prior generation.
	// A resync can start from an old position larger than the new end.
	b := binary.AppendVarint(generation[:], cp.Position)
	b = binary.AppendVarint(b, cp.End)
	switch cp.Previous {
	case "":
		// No previous checkpoint.
	case cp.Generation:
		b = append(b, 1)
	default:
		previous, err := uuid.Parse(cp.Previous)
		if err != nil {
			return "", err
		}
		b = append(b, previous[:]...)
	}
	raw, err := c.sealBound(b, cp.binding())
	if err != nil {
		return "", err
	}
	return checkpointPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func (c *tokenCipher) openCheckpoint(token, grant, instance, id string) (checkpoint, error) {
	encoded, compact := strings.CutPrefix(token, checkpointPrefix)
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || strings.ContainsAny(encoded, "\r\n") {
		return checkpoint{}, ErrResync
	}
	if !compact {
		// Pages issued before an upgrade remain confirmable.
		plain, err := c.open(raw)
		var old checkpoint
		if err != nil || !strings.HasPrefix(plain, "ack:") || json.Unmarshal([]byte(plain[4:]), &old) != nil ||
			old.Grant != grant || old.Instance != instance || old.ID != id {
			return checkpoint{}, ErrResync
		}
		return old, nil
	}
	cp := checkpoint{Grant: grant, Instance: instance, ID: id}
	b, err := c.openBound(raw, cp.binding())
	if err != nil || len(b) < 16 {
		return checkpoint{}, ErrResync
	}
	cp.Generation = uuid.UUID(b[:16]).String()
	position, n := binary.Varint(b[16:])
	if n <= 0 || position < 0 {
		return checkpoint{}, ErrResync
	}
	end, m := binary.Varint(b[16+n:])
	if m <= 0 || end < 0 {
		return checkpoint{}, ErrResync
	}
	cp.Position, cp.End = position, end
	tail := b[16+n+m:]
	switch {
	case len(tail) == 0:
	case len(tail) == 1 && tail[0] == 1:
		cp.Previous = cp.Generation
	case len(tail) == 16:
		cp.Previous = uuid.UUID(tail).String()
	default:
		return checkpoint{}, ErrResync
	}
	return cp, nil
}
