package common

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
)

// ReplyIDFormat selects the model's public reply ID format.
// The zero value delegates to the channel.
type ReplyIDFormat string

const (
	ReplyIDDeepSeek ReplyIDFormat = "DeepSeek"
	ReplyIDKimi     ReplyIDFormat = "Kimi"
)

func ModelReplyIDFormat(name string) ReplyIDFormat {
	name = name[strings.LastIndexByte(name, '/')+1:]
	name, _, _ = strings.Cut(name, "@")
	name = strings.ToLower(name)
	switch {
	case name == "deepseek" || strings.HasPrefix(name, "deepseek-"):
		return ReplyIDDeepSeek
	case name == "kimi" || strings.HasPrefix(name, "kimi-"):
		return ReplyIDKimi
	default:
		return ""
	}
}

func (format ReplyIDFormat) Normalize(id string) string {
	switch format {
	case ReplyIDDeepSeek:
		if parsed, err := uuid.Parse(id); len(id) == 36 && err == nil {
			return parsed.String()
		}
		return uuid.NewString()
	case ReplyIDKimi:
		const prefix = "chatcmpl-"
		var suffix [12]byte
		if text, ok := strings.CutPrefix(id, prefix); ok && len(text) == hex.EncodedLen(len(suffix)) {
			if _, err := hex.Decode(suffix[:], []byte(text)); err == nil {
				// The writer may reuse the input buffer for the next stream chunk.
				return prefix + hex.EncodeToString(suffix[:])
			}
		}
		rand.Read(suffix[:])
		return prefix + hex.EncodeToString(suffix[:])
	default:
		return id
	}
}
