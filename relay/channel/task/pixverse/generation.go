package pixverse

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

const (
	minVideoSeconds     = 3
	maxOutputSeconds    = min(60, relaycommon.MaxTaskDurationSeconds)
	maxReferenceSeconds = 30
)

type imageReference struct {
	ID   *int64  `json:"img_id,omitempty"`
	URL  *string `json:"img_url,omitempty"`
	Name *string `json:"ref_name,omitempty"`
}

type videoReference struct {
	ID   *int64  `json:"video_media_id,omitempty"`
	URL  *string `json:"video_url,omitempty"`
	Name *string `json:"ref_name,omitempty"`
}

type audioReference struct {
	ID   *int64  `json:"audio_media_id,omitempty"`
	URL  *string `json:"audio_url,omitempty"`
	Name *string `json:"ref_name,omitempty"`
}

// The payload validated before reservation is also the payload sent upstream.
// Only the gateway model selects the PixVerse version and endpoint.
type generationRequest struct {
	Model       string           `json:"model"`
	Prompt      *string          `json:"prompt,omitempty"`
	Duration    int              `json:"duration"`
	Quality     string           `json:"quality"`
	AspectRatio *string          `json:"aspect_ratio,omitempty"`
	Seed        *int64           `json:"seed,omitempty"`
	Audio       *bool            `json:"generate_audio_switch,omitempty"`
	ImageID     *int64           `json:"img_id,omitempty"`
	ImageURL    *string          `json:"img_url,omitempty"`
	Images      []imageReference `json:"image_references,omitempty"`
	Videos      []videoReference `json:"video_references,omitempty"`
	Audios      []audioReference `json:"audio_references,omitempty"`
}

type videoInput struct {
	generationRequest
	Image      *string                     `json:"image,omitempty"`
	ImagesList []string                    `json:"images,omitempty"`
	References []relaycommon.TaskReference `json:"references,omitempty"`
	Size       string                      `json:"size,omitempty"`
	FirstID    *int64                      `json:"first_frame_img,omitempty"`
	FirstURL   *string                     `json:"first_frame_img_url,omitempty"`
	LastID     *int64                      `json:"last_frame_img,omitempty"`
	LastURL    *string                     `json:"last_frame_img_url,omitempty"`
}

func decodeVideoInput(c *gin.Context) (*videoInput, error) {
	// Keep numeric asset IDs intact even above the float64 precision limit.
	fields := make(map[string]common.RawMessage)
	if c.ContentType() == "multipart/form-data" {
		form, err := common.ParseMultipartFormReusable(c)
		if err != nil {
			return nil, err
		}
		defer form.RemoveAll()
		if len(form.File) > 0 {
			return nil, errors.New("PixVerse V7 requires media URLs or uploaded asset IDs")
		}
		for key, values := range form.Value {
			if len(values) == 1 {
				fields[key], err = common.Marshal(values[0])
			} else {
				fields[key], err = common.Marshal(values)
			}
			if err != nil {
				return nil, err
			}
		}
	} else if err := common.UnmarshalBodyReusable(c, &fields); err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, errors.New("missing PixVerse request")
	}
	if raw, ok := fields["metadata"]; ok {
		delete(fields, "metadata")
		var metadata map[string]common.RawMessage
		if err := common.UnmarshalJsonStr(common.JsonRawMessageToString(raw), &metadata); err != nil {
			return nil, errors.New("metadata must be an object")
		}
		for key, value := range metadata {
			if _, exists := fields[key]; exists || strings.EqualFold(key, "model") {
				return nil, fmt.Errorf("metadata cannot override %s", key)
			}
			fields[key] = value
		}
	}

	for alias, key := range map[string]string{
		"seconds": "duration", "resolution": "quality",
		"generate_audio": "generate_audio_switch", "input_reference": "image",
	} {
		if raw, ok := fields[alias]; ok {
			if _, duplicate := fields[key]; duplicate {
				return nil, fmt.Errorf("provide only one of %s and %s", alias, key)
			}
			fields[key] = raw
			delete(fields, alias)
		}
	}
	isForm := c.ContentType() == "multipart/form-data" || c.ContentType() == "application/x-www-form-urlencoded"
	for key, raw := range fields {
		if string(raw) == "null" || key != strings.ToLower(key) {
			return nil, fmt.Errorf("invalid %s", key)
		}
		if len(raw) == 0 || raw[0] != '"' || (!isForm && key != "duration") {
			continue
		}
		switch key {
		case "duration", "seed", "img_id", "first_frame_img", "last_frame_img":
			n, err := strconv.ParseInt(common.JsonRawMessageToString(raw), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s must be an integer", key)
			}
			fields[key] = common.RawMessage(strconv.FormatInt(n, 10))
		case "images", "generate_audio_switch", "references", "image_references", "video_references", "audio_references":
			field := strings.TrimSpace(common.JsonRawMessageToString(raw))
			if key == "images" && !strings.HasPrefix(field, "[") {
				fields[key], _ = common.Marshal([]string{field})
				continue
			}
			var value common.RawMessage
			if err := common.UnmarshalJsonStr(field, &value); err != nil || string(value) == "null" {
				return nil, fmt.Errorf("invalid %s", key)
			}
			fields[key] = value
		}
	}
	data, err := common.Marshal(fields)
	if err != nil {
		return nil, err
	}
	in := &videoInput{}
	in.Duration, in.Quality = 5, "720p"
	if err := common.DecodeStrictJsonBody(bytes.NewReader(data), in); err != nil {
		return nil, err
	}
	if in.Size != "" {
		var quality, ratio string
		switch strings.ToLower(in.Size) {
		case "1280x720":
			quality, ratio = "720p", "16:9"
		case "720x1280":
			quality, ratio = "720p", "9:16"
		case "1920x1080":
			quality, ratio = "1080p", "16:9"
		case "1080x1920":
			quality, ratio = "1080p", "9:16"
		case "2560x1440":
			quality, ratio = "2k", "16:9"
		case "1440x2560":
			quality, ratio = "2k", "9:16"
		default:
			return nil, errors.New("unsupported PixVerse size")
		}
		if (fields["quality"] != nil && !strings.EqualFold(in.Quality, quality)) || (in.AspectRatio != nil && *in.AspectRatio != ratio) {
			return nil, errors.New("size conflicts with quality or aspect_ratio")
		}
		in.Quality, in.AspectRatio = quality, &ratio
	}
	in.Quality = strings.ToLower(in.Quality)
	if in.Image != nil {
		if in.ImagesList != nil {
			return nil, errors.New("provide only one image input")
		}
		in.ImagesList = []string{*in.Image}
	}
	if in.Seed != nil && (*in.Seed < 0 || *in.Seed > math.MaxInt32) {
		return nil, errors.New("seed must be between 0 and 2147483647")
	}
	return in, nil
}

func validateSource(id *int64, source *string) error {
	if (id == nil) == (source == nil) {
		return errors.New("provide exactly one asset ID or URL")
	}
	if id != nil {
		if *id <= 0 {
			return errors.New("asset ID must be positive")
		}
		return nil
	}
	u, err := url.Parse(*source)
	if err != nil || len(*source) > 2048 || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Port() != "" && u.Port() != "80" && u.Port() != "443") {
		return errors.New("expected an HTTP(S) media URL on port 80 or 443, up to 2048 bytes")
	}
	return nil
}

func (in *videoInput) normalizeMedia(modelName string) error {
	if (in.ImagesList != nil && len(in.ImagesList) == 0) || (in.References != nil && len(in.References) == 0) ||
		(in.Images != nil && len(in.Images) == 0) || (in.Videos != nil && len(in.Videos) == 0) || (in.Audios != nil && len(in.Audios) == 0) {
		return errors.New("empty reference list")
	}
	native := in.ImageID != nil || in.ImageURL != nil || len(in.Images)+len(in.Videos)+len(in.Audios) > 0
	frames := in.FirstID != nil || in.FirstURL != nil || in.LastID != nil || in.LastURL != nil
	formats := 0
	for _, present := range []bool{native, frames, in.ImagesList != nil, in.References != nil} {
		if present {
			formats++
		}
	}
	if formats > 1 {
		return errors.New("use only one PixVerse media input format")
	}
	if len(in.ImagesList) > 30 || len(in.References) > 40 {
		return errors.New("too many PixVerse V7 references")
	}
	if len(in.ImagesList) == 1 && modelName != "pixverse-v7-fusion" {
		in.ImageURL = &in.ImagesList[0]
	} else {
		for i := range in.ImagesList {
			in.Images = append(in.Images, imageReference{URL: &in.ImagesList[i]})
		}
	}
	firstName, lastName := relaycommon.RefRoleFirstFrame, relaycommon.RefRoleLastFrame
	for i := range in.References {
		ref := &in.References[i]
		var name *string
		if ref.ID != "" {
			name = &ref.ID
		}
		switch ref.Role {
		case relaycommon.RefRoleFirstFrame, relaycommon.RefRoleLastFrame:
			if ref.Type != "" && ref.Type != relaycommon.RefTypeImage {
				return errors.New("frame references must be images")
			}
			if ref.Role == relaycommon.RefRoleFirstFrame && in.FirstURL == nil {
				in.FirstURL = &ref.URL
				firstName = cmp.Or(ref.ID, firstName)
			} else if ref.Role == relaycommon.RefRoleLastFrame && in.LastURL == nil {
				in.LastURL = &ref.URL
				lastName = cmp.Or(ref.ID, lastName)
			} else {
				return errors.New("duplicate frame reference")
			}
			continue
		case relaycommon.RefRoleReferenceImage, relaycommon.RefRoleReferenceAudio, relaycommon.RefRoleReferenceVideo:
			kind := strings.TrimPrefix(ref.Role, "reference_")
			if ref.Type != "" && ref.Type != kind {
				return errors.New("reference type and role disagree")
			}
			ref.Type = kind
		case "":
		default:
			return fmt.Errorf("unsupported V7 reference role %q", ref.Role)
		}
		switch ref.Type {
		case "", relaycommon.RefTypeImage:
			in.Images = append(in.Images, imageReference{URL: &ref.URL, Name: name})
		case relaycommon.RefTypeVideo:
			in.Videos = append(in.Videos, videoReference{URL: &ref.URL, Name: name})
		case relaycommon.RefTypeAudio:
			in.Audios = append(in.Audios, audioReference{URL: &ref.URL, Name: name})
		default:
			return errors.New("unsupported reference type")
		}
	}
	if in.LastID != nil || in.LastURL != nil {
		if len(in.Images)+len(in.Videos)+len(in.Audios) > 0 {
			return errors.New("frame pairs cannot be combined with other references")
		}
		// V7 Fusion takes named references, not hard constraints on either frame.
		in.Images = []imageReference{
			{ID: in.FirstID, URL: in.FirstURL, Name: &firstName},
			{ID: in.LastID, URL: in.LastURL, Name: &lastName},
		}
	} else if in.FirstID != nil || in.FirstURL != nil {
		in.ImageID, in.ImageURL = in.FirstID, in.FirstURL
	}
	return nil
}

func (in *videoInput) v7Action(modelName string) (string, error) {
	in.Model = "v7"
	if in.Duration < minVideoSeconds || in.Duration > maxOutputSeconds {
		return "", errors.New("PixVerse V7 duration must be between 3 and 60 seconds")
	}
	if !slices.Contains([]string{"480p", "720p", "1080p", "2k"}, in.Quality) {
		return "", errors.New("PixVerse V7 quality must be 480p, 720p, 1080p or 2k")
	}
	if err := in.normalizeMedia(modelName); err != nil {
		return "", err
	}
	fusion := len(in.Images)+len(in.Videos)+len(in.Audios) > 0
	if in.ImageID != nil || in.ImageURL != nil {
		if fusion || (modelName != "pixverse-v7" && modelName != "pixverse-v7-i2v") {
			return "", errors.New("single-image input requires PixVerse V7 image-to-video")
		}
		if err := validateSource(in.ImageID, in.ImageURL); err != nil {
			return "", err
		}
		in.AspectRatio = nil // Image-to-video follows the image dimensions.
		return constant.TaskActionImageGenerate, nil
	}
	visual := len(in.Images)+len(in.Videos) > 0
	if (visual || !fusion) && (in.Prompt == nil || strings.TrimSpace(*in.Prompt) == "") {
		return "", errors.New("prompt is required")
	}
	if in.AspectRatio == nil {
		in.AspectRatio = new("16:9")
	}
	if !slices.Contains([]string{"16:9", "9:16", "4:3", "3:4", "1:1", "2:3", "3:2", "21:9"}, *in.AspectRatio) && !(*in.AspectRatio == "auto" && visual) {
		return "", errors.New("invalid PixVerse aspect_ratio")
	}
	if !fusion {
		if modelName != "pixverse-v7" && modelName != "pixverse-v7-t2v" {
			return "", errors.New("missing PixVerse media input")
		}
		return constant.TaskActionTextGenerate, nil
	}
	if modelName != "pixverse-v7" && modelName != "pixverse-v7-fusion" {
		return "", errors.New("reference inputs require PixVerse V7 Fusion")
	}
	if len(in.Images) > 30 || len(in.Videos) > 5 || len(in.Audios) > 5 {
		return "", errors.New("V7 Fusion accepts up to 30 images, 5 videos and 5 audio clips")
	}
	names := make(map[string]bool)
	for _, ref := range in.Images {
		if err := validateReference(ref.ID, ref.URL, ref.Name, names); err != nil {
			return "", err
		}
	}
	for _, ref := range in.Videos {
		if err := validateReference(ref.ID, ref.URL, ref.Name, names); err != nil {
			return "", err
		}
	}
	for _, ref := range in.Audios {
		if err := validateReference(ref.ID, ref.URL, ref.Name, names); err != nil {
			return "", err
		}
	}
	return constant.TaskActionReferenceGenerate, nil
}

func validateReference(id *int64, source, name *string, names map[string]bool) error {
	if err := validateSource(id, source); err != nil {
		return err
	}
	if name != nil {
		if *name == "" || strings.TrimSpace(*name) != *name || strings.HasPrefix(*name, "@") || names[*name] {
			return errors.New("ref_name must be unique and nonblank without a leading @")
		}
		names[*name] = true
	}
	return nil
}

func (a *TaskAdaptor) ExtractUsageFacts(_ *gin.Context, _ *relaycommon.RelayInfo) map[string]any {
	body := a.generation
	if body == nil {
		return nil
	}
	// PixVerse reports the rounded aggregate input duration only on success.
	input := 0
	if len(body.Videos) > 0 {
		input = maxReferenceSeconds
	}
	return map[string]any{"resolution": body.Quality, "input_seconds": float64(input), "output_seconds": float64(body.Duration)}
}
