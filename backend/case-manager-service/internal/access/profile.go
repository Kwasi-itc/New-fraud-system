package access

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/mail"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

type Profile struct {
	Name       string `json:"name"`
	Email      string `json:"email"`
	PictureURL string `json:"profile_picture_url,omitempty"`
}

var ErrProfile = errors.New("provide a name, valid email and optional HTTPS profile picture URL")

func DecodeProfile(value string) (Profile, error) {
	var profile Profile
	if len(value) > 4096 {
		return profile, ErrProfile
	}
	decoder := json.NewDecoder(base64.NewDecoder(base64.RawURLEncoding, strings.NewReader(value)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&profile) != nil || decoder.Decode(new(any)) != io.EOF {
		return Profile{}, ErrProfile
	}
	return profile, nil
}

// WithProfile binds self-reported metadata to this tenant only. A changed
// profile gets a new attribution key, even when it reuses an email address.
func WithProfile(ctx context.Context, profile Profile) (context.Context, error) {
	p, ok := FromContext(ctx)
	if !ok || !p.Workspace || p.Kind != User || p.TenantID == uuid.Nil || p.Profile != nil {
		return ctx, ErrProfile
	}
	profile.Name = strings.TrimSpace(profile.Name)
	profile.Email = strings.ToLower(strings.TrimSpace(profile.Email))
	profile.PictureURL = strings.TrimSpace(profile.PictureURL)
	addr, err := mail.ParseAddress(profile.Email)
	if err != nil || addr.Address != profile.Email || len(profile.Email) > 254 || profile.Name == "" || utf8.RuneCountInString(profile.Name) > 100 ||
		strings.IndexFunc(profile.Name+profile.Email+profile.PictureURL, unicode.IsControl) != -1 {
		return ctx, ErrProfile
	}
	if profile.PictureURL != "" {
		u, err := url.Parse(profile.PictureURL)
		if len(profile.PictureURL) > 2048 || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return ctx, ErrProfile
		}
	}
	p.Profile = &profile
	p.Subject = uuid.NewSHA1(p.TenantID, []byte("case-profile\x00"+profile.Email+"\x00"+profile.Name+"\x00"+profile.PictureURL)).String()
	return WithPrincipal(ctx, p), nil
}
