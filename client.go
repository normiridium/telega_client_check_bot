package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type lookupClient interface {
	lookup(userID int64) (bool, error)
}

type TelegaClient struct {
	httpClient *http.Client
}

type anonymLoginResponse struct {
	SessionKey string `json:"session_key"`
}

type externalUserID struct {
	ID string `json:"id"`
}

type okIDItem struct {
	ExternalUserID externalUserID `json:"external_user_id"`
}

type lookupResponse struct {
	IDs []okIDItem `json:"ids"`
}

func newTelegaClient(timeout time.Duration) *TelegaClient {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &TelegaClient{httpClient: &http.Client{Timeout: timeout}}
}

func (c *TelegaClient) postForm(path string, form url.Values, out any) error {
	fullURL := callsBaseURL + path
	req, err := http.NewRequest(http.MethodPost, fullURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return err
	}
	return nil
}

func (c *TelegaClient) lookup(userID int64) (bool, error) {
	if userID <= 0 {
		return false, errors.New("invalid user id")
	}

	authForm := url.Values{}
	authForm.Set("application_key", callsAPIKey)
	authForm.Set("session_data", sessionData)

	var authResp anonymLoginResponse
	if err := c.postForm("/api/auth/anonymLogin", authForm, &authResp); err != nil {
		return false, err
	}
	if strings.TrimSpace(authResp.SessionKey) == "" {
		return false, errors.New("missing session_key")
	}

	lookupForm := url.Values{}
	lookupForm.Set("application_key", callsAPIKey)
	lookupForm.Set("session_key", authResp.SessionKey)
	lookupForm.Set("externalIds", fmt.Sprintf(`[{"id":"%d","ok_anonym":false}]`, userID))

	var lookupResp lookupResponse
	if err := c.postForm("/api/vchat/getOkIdsByExternalIds", lookupForm, &lookupResp); err != nil {
		return false, err
	}

	target := strconv.FormatInt(userID, 10)
	for _, item := range lookupResp.IDs {
		if item.ExternalUserID.ID == target {
			return true, nil
		}
	}
	return false, nil
}
