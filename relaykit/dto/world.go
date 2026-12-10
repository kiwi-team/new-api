package dto

// WorldCreate seeds a single live simulation. Duration is optional on the wire.
type WorldCreate struct {
	Prompt             *string      `json:"prompt,omitempty"`
	ReferenceImage     *WorldImage  `json:"reference_image,omitempty"`
	CharacterImages    []WorldImage `json:"character_images,omitempty"`
	Seed               *int         `json:"seed,omitempty"`
	MaxDurationSeconds *int         `json:"max_duration_seconds,omitempty"`
}

type WorldImage struct {
	MimeType string `json:"mime_type"`
	Data     []byte `json:"data"`
}

type WorldCommand struct {
	Type    string       `json:"type"`
	EventID string       `json:"event_id,omitempty"`
	WorldID string       `json:"world_id,omitempty"`
	World   *WorldCreate `json:"world,omitempty"`
	Keys    []string     `json:"keys,omitzero"`
	Name    string       `json:"name,omitempty"`
	Paused  *bool        `json:"paused,omitempty"`
	Text    *string      `json:"text,omitempty"`
	Media   *struct {
		Transport  string `json:"transport"`
		VideoCodec string `json:"video_codec,omitempty"`
		AudioCodec string `json:"audio_codec,omitempty"`
	} `json:"media,omitempty"`
}
