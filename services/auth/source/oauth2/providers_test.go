// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package oauth2

import (
	"testing"
	"time"

	"gitea.dev/modules/util"

	"github.com/markbates/goth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestGiteaProviderRequiresExplicitEndpoints(t *testing.T) {
	settings := gothProviders["gitea"].CustomURLSettings()
	assert.Empty(t, settings.AuthURL.Value)
	assert.Empty(t, settings.TokenURL.Value)
	assert.Empty(t, settings.ProfileURL.Value)

	const (
		authURL    = "https://login.example.org/login/oauth/authorize"
		tokenURL   = "https://login.example.org/login/oauth/access_token"
		profileURL = "https://login.example.org/api/v1/user"
	)
	for _, mapping := range []*CustomURLMapping{
		nil,
		{TokenURL: tokenURL, ProfileURL: profileURL},
		{AuthURL: authURL, ProfileURL: profileURL},
		{AuthURL: authURL, TokenURL: tokenURL},
		{AuthURL: authURL, TokenURL: tokenURL, ProfileURL: "/api/v1/user"},
	} {
		_, err := createProvider("login", &Source{Provider: "gitea", CustomURLMapping: mapping})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}

	provider, err := createProvider("login", &Source{
		Provider:         "gitea",
		CustomURLMapping: &CustomURLMapping{AuthURL: authURL, TokenURL: tokenURL, ProfileURL: profileURL},
	})
	require.NoError(t, err)
	session, err := provider.BeginAuth("state")
	require.NoError(t, err)
	location, err := session.GetAuthURL()
	require.NoError(t, err)
	assert.Contains(t, location, authURL+"?")
}

type fakeProvider struct{}

func (p *fakeProvider) Name() string {
	return "fake"
}

func (p *fakeProvider) SetName(name string) {}

func (p *fakeProvider) BeginAuth(state string) (goth.Session, error) {
	return nil, nil //nolint:nilnil // the auth method is not applicable
}

func (p *fakeProvider) UnmarshalSession(string) (goth.Session, error) {
	return nil, nil //nolint:nilnil // the auth method is not applicable
}

func (p *fakeProvider) FetchUser(goth.Session) (goth.User, error) {
	return goth.User{}, nil
}

func (p *fakeProvider) Debug(bool) {
}

func (p *fakeProvider) RefreshToken(refreshToken string) (*oauth2.Token, error) {
	switch refreshToken {
	case "expired":
		return nil, &oauth2.RetrieveError{
			ErrorCode: "invalid_grant",
		}
	default:
		return &oauth2.Token{
			AccessToken:  "token",
			TokenType:    "Bearer",
			RefreshToken: "refresh",
			Expiry:       time.Now().Add(time.Hour),
		}, nil
	}
}

func (p *fakeProvider) RefreshTokenAvailable() bool {
	return true
}

func init() {
	RegisterGothProvider(
		NewSimpleProvider("fake", "Fake", []string{"account"},
			func(clientKey, secret, callbackURL string, scopes ...string) goth.Provider {
				return &fakeProvider{}
			}))
}
