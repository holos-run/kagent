package namespacefile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// Grants are the groups that may act in one namespace. It is a list of groups,
// which may take every action, or both lists by name:
//
//	["/projects/team-a/roles/owner"]
//	{change: ["/projects/team-a/roles/owner"], use: ["/projects/team-a/roles/viewer"]}
type Grants struct {
	// Change are the groups that may take every action in the namespace.
	Change []string `json:"change,omitempty"`
	// Use are the groups that may talk to its agents and not change them.
	Use []string `json:"use,omitempty"`
}

// UnmarshalJSON reads either form. Unknown fields are errors, so a misspelled
// key cannot silently withhold access.
func (g *Grants) UnmarshalJSON(data []byte) error {
	*g = Grants{}
	switch trimmed := bytes.TrimSpace(data); {
	case bytes.Equal(trimmed, []byte("null")):
		return nil
	case bytes.HasPrefix(trimmed, []byte("[")):
		return json.Unmarshal(trimmed, &g.Change)
	default:
		type fields Grants
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.DisallowUnknownFields()
		return decoder.Decode((*fields)(g))
	}
}

// Validate refuses an empty group name, which no caller should match.
func (g Grants) Validate() error {
	if slices.Contains(g.Change, "") || slices.Contains(g.Use, "") {
		return fmt.Errorf("group names must not be empty")
	}
	return nil
}

// With returns the groups of both grants.
func (g Grants) With(other Grants) Grants {
	return Grants{
		Change: slices.Concat(g.Change, other.Change),
		Use:    slices.Concat(g.Use, other.Use),
	}
}
