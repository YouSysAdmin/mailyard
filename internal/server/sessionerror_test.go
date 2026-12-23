// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/sessioncache"
	"github.com/yousysadmin/mailyard/internal/core/store"
	sessmodel "github.com/yousysadmin/mailyard/internal/models/session"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

type oneSession struct {
	store.SessionStore
	sess *sessmodel.Session
	err  error
}

func (s oneSession) Get(context.Context, string) (*sessmodel.Session, error) { return s.sess, s.err }

type oneUser struct {
	store.UserStore
	u *usermodel.User
}

func (s oneUser) GetByID(context.Context, string) (*usermodel.User, error) { return s.u, nil }

// A session row that could not be read is a 500 on both gates. A 401
// signed every console out for the length of a database blip. And a
// disabled account is out of the pages as well as the API.
func TestTheGatesTellAFailureFromARefusal(t *testing.T) {
	now := time.Now().UTC()
	live := &sessmodel.Session{ID: "s", UserID: "u", LastSeenAt: now, ExpiresAt: now.Add(time.Hour)}
	for _, tc := range []struct {
		name     string
		sessions oneSession
		user     *usermodel.User
		want     int
	}{
		{"live", oneSession{sess: live}, &usermodel.User{ID: "u"}, http.StatusOK},
		{"unreadable", oneSession{err: errors.New("connection refused")}, &usermodel.User{ID: "u"}, http.StatusInternalServerError},
		{"purged", oneSession{}, &usermodel.User{ID: "u"}, http.StatusUnauthorized},
		{"disabled", oneSession{sess: live}, &usermodel.User{ID: "u", Disabled: true}, http.StatusUnauthorized},
		{"deleted", oneSession{sess: live}, nil, http.StatusUnauthorized},
	} {
		rt := &env.Runtime{
			Config: &env.Config{}, Sessions: sessioncache.New(),
			Store: &store.Store{Session: tc.sessions, User: oneUser{u: tc.user}},
		}
		rt.Config.Server.PublicURL = "http://mail.example.com"
		rt.Config.Auth.JWTSecret = "jwt-secret-jwt-secret-jwt-secret-jwt"
		token, err := authenticator.CreateToken(
			crypto.DeriveKey(rt.Config.Auth.JWTSecret, crypto.KeySession), "u", "a@example.com", "s", time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		app := fiber.New()
		ok := func(c fiber.Ctx) error { return c.SendStatus(http.StatusOK) }
		app.Get("/api", requireAuth(rt), ok)
		app.Get("/page", requirePageAuth(rt), ok)
		for _, path := range []string{"/api", "/page"} {
			req := httptest.NewRequest(http.MethodGet, "http://mail.example.com"+path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			res, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			_ = res.Body.Close()
			if res.StatusCode != tc.want {
				t.Errorf("%s %s answered %d, want %d", tc.name, path, res.StatusCode, tc.want)
			}
		}
	}
}
