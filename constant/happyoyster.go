package constant

import "slices"

const (
	HappyOysterAdventure   = "happyoyster-1.0-adventure"
	HappyOysterAdventure15 = "happyoyster-1.5-adventure"
	HappyOysterDirecting   = "happyoyster-1.0-directing"
)

func HappyOysterModels() []string {
	return []string{HappyOysterAdventure, HappyOysterAdventure15, HappyOysterDirecting}
}

func IsHappyOysterModel(name string) bool {
	return slices.Contains(HappyOysterModels(), name)
}

func HappyOysterModel(name string) string {
	if name == "" {
		return HappyOysterAdventure
	}
	return name
}

func HappyOysterAPIPath(name string) string {
	return "/api/v2/apps/" + HappyOysterModel(name) + "/openapi/v1"
}

func HappyOysterClientScope(name, path string) string {
	switch path {
	case "/worlds/build-status":
		return "world:build-status"
	case "/travels/enter-travel":
		return "travel:enter"
	case "/travels/status":
		return "travel:status"
	case "/travels/end":
		return "travel:end"
	}
	if name == HappyOysterAdventure15 && path == "/travels/instruct" {
		return "travel:instruct"
	}
	if name == HappyOysterDirecting {
		switch path {
		case "/travels/rewind", "/travels/pause", "/travels/resume", "/travels/instruct", "/travels/update-script":
			return "travel:" + path[len("/travels/"):]
		}
	}
	return ""
}
