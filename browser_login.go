package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

const BROWSER_LOGIN_TIMEOUT = 10 * time.Minute

type loginResponseError struct {
	status string
	body   []byte
}

func (e *loginResponseError) Error() string {
	return fmt.Sprintf("login %s: %s", e.status, e.body)
}

func isRecaptchaLoginError(err error) bool {
	var loginErr *loginResponseError
	if !errors.As(err, &loginErr) {
		return false
	}

	var response struct {
		Error struct {
			Message      string `json:"message"`
			InternalCode string `json:"internal_code"`
		} `json:"error"`
	}
	if json.Unmarshal(loginErr.body, &response) != nil {
		return false
	}

	return strings.Contains(strings.ToLower(response.Error.Message), "recaptcha") ||
		strings.Contains(strings.ToUpper(response.Error.InternalCode), "RECAPTCHA") ||
		response.Error.InternalCode == "APPERR14141414"
}

func loginInBrowser(svc serviceCfg) (*loginResp, error) {
	timeoutCtx, cancelTimeout := context.WithTimeout(context.Background(), BROWSER_LOGIN_TIMEOUT)
	defer cancelTimeout()

	ctx, cancelBrowser := chromedp.NewContext(timeoutCtx, chromedp.WithVisibleWindow())
	defer cancelBrowser()

	type result struct {
		login *loginResp
		err   error
	}
	results := make(chan result, 1)
	var pendingMu sync.Mutex
	pending := make(map[network.RequestID]string)
	loginAttempts := 0
	var lastResponseMu sync.Mutex
	lastResponse := ""
	setLastResponse := func(message string) {
		lastResponseMu.Lock()
		lastResponse = message
		lastResponseMu.Unlock()
	}
	reportBrowserResponse := func(message string) {
		setLastResponse(message)
		fmt.Printf("Zinio has not confirmed sign-in yet: %s\n", message)
	}

	if err := chromedp.Listen(ctx, func(event any) {
		switch event := event.(type) {
		case *network.EventRequestWillBeSent:
			if isZinioLoginRequest(event.Request.Method, event.Request.URL, svc.baseURL) {
				pendingMu.Lock()
				pending[event.RequestID] = event.Request.URL
				pendingMu.Unlock()
				loginAttempts++
				fmt.Printf("Zinio login request #%d detected; waiting for confirmation...\n", loginAttempts)
			}
		case *network.EventLoadingFinished:
			pendingMu.Lock()
			loginURL, isLogin := pending[event.RequestID]
			delete(pending, event.RequestID)
			pendingMu.Unlock()
			if !isLogin {
				return
			}

			go func(requestID network.RequestID, requestURL string) {
				target := chromedp.FromContext(ctx).Target
				body, err := cdp.Call(ctx, target, network.GetResponseBody, network.GetResponseBodyParams{
					RequestID: requestID,
				})
				if err != nil {
					select {
					case results <- result{err: fmt.Errorf("read Zinio login response from browser: %w", err)}:
					default:
					}
					return
				}

				cookies, err := cdp.Call(ctx, target, network.GetCookies, network.GetCookiesParams{
					URLs: []string{svc.baseURL, requestURL},
				})
				if err != nil {
					select {
					case results <- result{err: fmt.Errorf("read authenticated browser cookies: %w", err)}:
					default:
					}
					return
				}
				login, authenticated, err := browserLoginFromResponse(body.Body, cookies.Cookies)
				if err != nil {
					select {
					case results <- result{err: err}:
					default:
					}
					return
				}
				if !authenticated {
					reportBrowserResponse(browserLoginResponseMessage(body.Body))
					return
				}
				select {
				case results <- result{login: login, err: err}:
				default:
				}
			}(event.RequestID, loginURL)
		}
	}); err != nil {
		return nil, fmt.Errorf("start browser sign-in: %w", err)
	}

	if _, err := chromedp.Run(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
		_, err := cdp.Call(ctx, target, network.Enable, network.EnableParams{})
		if err != nil {
			return err
		}
		maxTotalBufferSize := int64(10 * 1024 * 1024)
		maxResourceBufferSize := int64(2 * 1024 * 1024)
		_, err = cdp.Call(ctx, target, network.ConfigureDurableMessages, network.ConfigureDurableMessagesParams{
			MaxTotalBufferSize:    &maxTotalBufferSize,
			MaxResourceBufferSize: &maxResourceBufferSize,
		})
		return err
	})); err != nil {
		return nil, fmt.Errorf("enable browser login response capture: %w", err)
	}
	if _, err := chromedp.Run(ctx, chromedp.Navigate(svc.baseURL+"/sign-in")); err != nil {
		return nil, fmt.Errorf("open Zinio sign-in page: %w", err)
	}

	fmt.Printf("Sign in and complete any CAPTCHA in the browser window. Do not close it; ZiniGo will close it and continue after confirming sign-in (waiting up to %s)...\n", BROWSER_LOGIN_TIMEOUT)
	select {
	case login := <-results:
		return login.login, login.err
	case <-timeoutCtx.Done():
		lastResponseMu.Lock()
		message := lastResponse
		lastResponseMu.Unlock()
		if message != "" {
			return nil, fmt.Errorf("browser sign-in timed out: %s", message)
		}
		return nil, fmt.Errorf("browser sign-in timed out after %s; complete sign-in and any CAPTCHA in the browser window", BROWSER_LOGIN_TIMEOUT)
	}
}

func isZinioLoginURL(rawURL, serviceURL string) bool {
	requestURL, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	baseURL, err := url.Parse(serviceURL)
	if err != nil {
		return false
	}
	requestHost := strings.ToLower(requestURL.Hostname())
	baseHost := strings.ToLower(baseURL.Hostname())
	serviceDomain := strings.TrimPrefix(baseHost, "www.")
	sameService := requestHost == serviceDomain || strings.HasSuffix(requestHost, "."+serviceDomain)
	path := strings.TrimRight(requestURL.Path, "/")
	return sameService && (path == loginPath || path == "/x7b9q-sync")
}

func isZinioLoginRequest(method, rawURL, serviceURL string) bool {
	return strings.EqualFold(method, http.MethodPost) && isZinioLoginURL(rawURL, serviceURL)
}

func browserLoginFromResponse(body []byte, browserCookies []*network.Cookie) (*loginResp, bool, error) {
	var response struct {
		Status json.RawMessage `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, false, fmt.Errorf("decode Zinio browser login response: %w", err)
	}

	var login loginResp
	statusKnown := false
	if len(response.Status) > 0 {
		statusKnown = json.Unmarshal(response.Status, &login.Status) == nil
	}
	if len(response.Data) > 0 {
		if err := json.Unmarshal(response.Data, &login.Data); err != nil {
			return nil, false, fmt.Errorf("decode Zinio browser login user: %w", err)
		}
	}

	login.cookies = make([]*http.Cookie, 0, len(browserCookies))
	for _, cookie := range browserCookies {
		httpCookie := &http.Cookie{
			Name:     cookie.Name,
			Value:    cookie.Value,
			Domain:   cookie.Domain,
			Path:     cookie.Path,
			Secure:   cookie.Secure,
			HttpOnly: cookie.HTTPOnly,
		}
		if cookie.Expires > 0 {
			httpCookie.Expires = time.Unix(int64(cookie.Expires), 0)
		}
		switch string(cookie.SameSite) {
		case "Strict":
			httpCookie.SameSite = http.SameSiteStrictMode
		case "Lax":
			httpCookie.SameSite = http.SameSiteLaxMode
		case "None":
			httpCookie.SameSite = http.SameSiteNoneMode
		}
		login.cookies = append(login.cookies, httpCookie)
		if cookie.Name == "zwrt" {
			login.token = cookie.Value
		}
	}
	if statusKnown && !login.Status {
		return nil, false, nil
	}
	if login.token == "" {
		return nil, false, errors.New("zwrt token not found in authenticated browser cookies")
	}
	if login.Data.User.UserIDString == "" {
		return nil, false, errors.New("user ID not found in Zinio browser login response")
	}
	return &login, true, nil
}

func browserLoginResponseMessage(body []byte) string {
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err == nil && response.Error.Message != "" {
		message := strings.ToLower(response.Error.Message)
		if strings.Contains(message, "recaptcha") && strings.Contains(message, "challenge required") {
			return "Zinio requires the interactive CAPTCHA. Complete it; if the sign-in page remains open, submit the form again."
		}
		return response.Error.Message
	}
	return "complete sign-in and any CAPTCHA in the browser, then wait for confirmation"
}
