// Package webclient is controlapi.API for a control panel that runs in a browser.
package webclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

// Request holds the arguments of every call. Each call uses only its own ones.
type Request struct {
	Profile    string                     `json:"profile,omitempty"`
	Values     map[string]json.RawMessage `json:"values,omitempty"`
	Confirmed  []settings.Risk            `json:"confirmed,omitempty"`
	UndoID     string                     `json:"undoId,omitempty"`
	Path       string                     `json:"path,omitempty"`
	Alias      string                     `json:"alias,omitempty"`
	MountID    string                     `json:"mountId,omitempty"`
	Class      string                     `json:"class,omitempty"`
	Language   string                     `json:"language,omitempty"`
	Restricted bool                       `json:"restricted,omitempty"`
	On         bool                       `json:"on,omitempty"`
	Version    string                     `json:"version,omitempty"`
}

// Client calls a webserver.Server.
type Client struct {
	Origin  string // such as http://127.0.0.1:4000
	Session string
	// SignedOut runs when the server does not know the session anymore.
	SignedOut func()
}

var _ api.API = (*Client)(nil)

func (c *Client) call(ctx context.Context, name string, args Request, out any) error {
	body, err := json.Marshal(args)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Origin+"/api/"+name, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Session)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("webjjonku-gui does not answer: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusOK {
		if out == nil {
			return nil
		}
		return json.Unmarshal(data, out)
	}
	if res.StatusCode == http.StatusUnauthorized && c.SignedOut != nil {
		c.SignedOut()
	}
	var known api.Error
	if json.Unmarshal(data, &known) == nil && known.Code != "" {
		return &known
	}
	return fmt.Errorf("webjjonku-gui answers %s", res.Status)
}

func (c *Client) State(ctx context.Context, profile string) (out api.State, err error) {
	err = c.call(ctx, "State", Request{Profile: profile}, &out)
	return out, err
}

func (c *Client) Save(ctx context.Context, profile string, values map[string]json.RawMessage, confirmed []settings.Risk) (out api.SaveResult, err error) {
	err = c.call(ctx, "Save", Request{Profile: profile, Values: values, Confirmed: confirmed}, &out)
	return out, err
}

func (c *Client) Undo(ctx context.Context, profile, undoID string) (out api.SaveResult, err error) {
	err = c.call(ctx, "Undo", Request{Profile: profile, UndoID: undoID}, &out)
	return out, err
}

func (c *Client) Secrets(ctx context.Context, profile string) (out api.Secrets, err error) {
	err = c.call(ctx, "Secrets", Request{Profile: profile}, &out)
	return out, err
}

func (c *Client) StartHub(ctx context.Context, profile string) error {
	return c.call(ctx, "StartHub", Request{Profile: profile}, nil)
}

func (c *Client) StopHub(ctx context.Context, profile string) error {
	return c.call(ctx, "StopHub", Request{Profile: profile}, nil)
}

func (c *Client) RestartHub(ctx context.Context, profile string, confirmed []settings.Risk) error {
	return c.call(ctx, "RestartHub", Request{Profile: profile, Confirmed: confirmed}, nil)
}

func (c *Client) Attach(ctx context.Context, profile, path, alias string, confirmed []settings.Risk) (out api.Folder, err error) {
	err = c.call(ctx, "Attach", Request{Profile: profile, Path: path, Alias: alias, Confirmed: confirmed}, &out)
	return out, err
}

func (c *Client) Detach(ctx context.Context, profile, mountID string) error {
	return c.call(ctx, "Detach", Request{Profile: profile, MountID: mountID}, nil)
}

func (c *Client) RotateKeys(ctx context.Context, profile string) error {
	return c.call(ctx, "RotateKeys", Request{Profile: profile}, nil)
}

func (c *Client) RevokeTokens(ctx context.Context, profile string) error {
	return c.call(ctx, "RevokeTokens", Request{Profile: profile}, nil)
}

func (c *Client) Doctor(ctx context.Context, profile string) (out api.Doctor, err error) {
	err = c.call(ctx, "Doctor", Request{Profile: profile}, &out)
	return out, err
}

func (c *Client) Failures(ctx context.Context, profile, class string) (out []api.Failure, err error) {
	err = c.call(ctx, "Failures", Request{Profile: profile, Class: class}, &out)
	return out, err
}

func (c *Client) CreateProfile(ctx context.Context, name string, restricted bool) error {
	return c.call(ctx, "CreateProfile", Request{Profile: name, Restricted: restricted}, nil)
}

func (c *Client) ListDirs(ctx context.Context, path string) (out api.DirList, err error) {
	err = c.call(ctx, "ListDirs", Request{Path: path}, &out)
	return out, err
}

func (c *Client) SetLanguage(ctx context.Context, lang string) error {
	return c.call(ctx, "SetLanguage", Request{Language: lang}, nil)
}

func (c *Client) SetAutoStart(ctx context.Context, profile string, on bool) error {
	return c.call(ctx, "SetAutoStart", Request{Profile: profile, On: on}, nil)
}

func (c *Client) LookForUpdate(ctx context.Context) error {
	return c.call(ctx, "LookForUpdate", Request{}, nil)
}

func (c *Client) InstallUpdate(ctx context.Context, version string) error {
	return c.call(ctx, "InstallUpdate", Request{Version: version}, nil)
}
