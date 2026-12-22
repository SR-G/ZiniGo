package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/network"
)

func TestIsRecaptchaLoginError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "invalid recaptcha token",
			err: &loginResponseError{
				status: "400 Bad Request",
				body:   []byte(`{"status":false,"error":{"message":"Invalid reCaptcha token","internal_code":"APPERR14141414"}}`),
			},
			want: true,
		},
		{
			name: "recaptcha internal code",
			err: &loginResponseError{
				status: "400 Bad Request",
				body:   []byte(`{"status":false,"error":{"message":"Request rejected","internal_code":"APPERR_RECAPTCHA_REQUIRED"}}`),
			},
			want: true,
		},
		{
			name: "invalid credentials",
			err: &loginResponseError{
				status: "401 Unauthorized",
				body:   []byte(`{"status":false,"error":{"message":"Invalid password","internal_code":"AUTH_INVALID"}}`),
			},
			want: false,
		},
		{
			name: "non-login error",
			err:  errors.New("connection refused"),
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isRecaptchaLoginError(test.err); got != test.want {
				t.Fatalf("isRecaptchaLoginError() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestIsZinioLoginURL(t *testing.T) {
	tests := []struct {
		name       string
		url        string
		serviceURL string
		want       bool
	}{
		{name: "service login endpoint", url: "https://www.zinio.com/api/x7b9q-sync", serviceURL: "https://www.zinio.com", want: true},
		{name: "query string", url: "https://www.zinio.com/api/x7b9q-sync?project=99", serviceURL: "https://www.zinio.com", want: true},
		{name: "API subdomain and unprefixed endpoint", url: "https://api.zinio.com/x7b9q-sync", serviceURL: "https://www.zinio.com", want: true},
		{name: "other host", url: "https://example.com/api/x7b9q-sync", serviceURL: "https://www.zinio.com", want: false},
		{name: "other endpoint", url: "https://www.zinio.com/api/reader/content", serviceURL: "https://www.zinio.com", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isZinioLoginURL(test.url, test.serviceURL); got != test.want {
				t.Fatalf("isZinioLoginURL() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestIsZinioLoginRequest(t *testing.T) {
	if !isZinioLoginRequest("POST", "https://api.zinio.com/x7b9q-sync", "https://www.zinio.com") {
		t.Fatal("login POST was not recognized")
	}
	if isZinioLoginRequest("OPTIONS", "https://api.zinio.com/x7b9q-sync", "https://www.zinio.com") {
		t.Fatal("CORS preflight was recognized as a login")
	}
}

func TestBrowserLoginFromResponse(t *testing.T) {
	body := []byte(`{"status":true,"data":{"user":{"user_id_string":"user-123"}}}`)
	cookies := []*network.Cookie{
		{Name: "zwrt", Value: "auth-token", Domain: ".zinio.com", Path: "/", Secure: true, HTTPOnly: true},
		{Name: "session", Value: "session-value", Domain: ".zinio.com", Path: "/"},
	}

	login, authenticated, err := browserLoginFromResponse(body, cookies)
	if err != nil {
		t.Fatalf("browserLoginFromResponse() error = %v", err)
	}
	if !authenticated {
		t.Fatal("browserLoginFromResponse() did not recognize a successful login")
	}
	if login.token != "auth-token" {
		t.Fatalf("token = %q, want %q", login.token, "auth-token")
	}
	if len(login.cookies) != 2 {
		t.Fatalf("cookie count = %d, want 2", len(login.cookies))
	}
	if !login.cookies[0].Secure || !login.cookies[0].HttpOnly {
		t.Fatal("browser cookie security attributes were not preserved")
	}
}

func TestBrowserLoginFromResponseUsesAuthCookieWhenStatusIsNotBoolean(t *testing.T) {
	body := []byte(`{"status":200,"data":{"user":{"user_id_string":"user-123"}}}`)
	cookies := []*network.Cookie{{Name: "zwrt", Value: "auth-token", Domain: ".zinio.com", Path: "/"}}

	login, authenticated, err := browserLoginFromResponse(body, cookies)
	if err != nil {
		t.Fatalf("browserLoginFromResponse() error = %v", err)
	}
	if !authenticated || login.token != "auth-token" {
		t.Fatalf("login = %#v, authenticated = %v; want authenticated login", login, authenticated)
	}
}

func TestBrowserLoginFromResponseIncompleteAndRejected(t *testing.T) {
	tests := []struct {
		name    string
		body    []byte
		cookies []*network.Cookie
		wantErr bool
	}{
		{
			name:    "captcha response is not authenticated",
			body:    []byte(`{"status":false,"error":{"message":"Invalid reCaptcha token"}}`),
			wantErr: false,
		},
		{
			name:    "successful response requires auth cookie",
			body:    []byte(`{"status":true}`),
			wantErr: true,
		},
		{
			name:    "malformed response",
			body:    []byte(`{`),
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			login, authenticated, err := browserLoginFromResponse(test.body, test.cookies)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if authenticated || login != nil {
				t.Fatalf("rejected response returned login = %#v, authenticated = %v", login, authenticated)
			}
		})
	}
}

func TestBrowserLoginResponseMessageForCaptchaChallenge(t *testing.T) {
	body := []byte(`{"error":{"message":"reCaptcha challenge required"}}`)
	got := browserLoginResponseMessage(body)
	if !strings.Contains(got, "submit the form again") {
		t.Fatalf("browserLoginResponseMessage() = %q, want resubmission guidance", got)
	}
}
