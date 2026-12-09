package platform

import "time"

type CustomList struct {
	ID          string
	TenantID    string
	Name        string
	Description string
	Kind        string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type CustomListEntry struct {
	ID        string
	TenantID  string
	ListID    *string
	ListName  string
	Value     string
	CreatedAt time.Time
	// ExpiresAt is optional. An entry is active while ExpiresAt is nil or
	// strictly after the evaluation instant.
	ExpiresAt *time.Time
}

// ActiveAt reports whether the entry is unexpired at the given instant.
func (e CustomListEntry) ActiveAt(at time.Time) bool {
	return e.ExpiresAt == nil || e.ExpiresAt.After(at)
}

type RecordTag struct {
	ID         string
	TenantID   string
	ObjectType string
	ObjectID   string
	Tag        string
	CreatedAt  time.Time
}

type RiskSnapshot struct {
	ID         string
	TenantID   string
	ObjectType string
	ObjectID   string
	RiskLevel  string
	CreatedAt  time.Time
}

type IPFlag struct {
	ID        string
	TenantID  string
	IPAddress string
	Flag      string
	CreatedAt time.Time
}
