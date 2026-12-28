package models

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	huggingfaceconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/web"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
)

// Keys for the upload's fields.
const (
	tokenField  = "token"
	publicField = "public"
)

// Dataset names of trace and trajectory uploads.
const (
	traceDataset      = "icebath-traces"
	trajectoryDataset = "icebath-trajectories"
)

// uploads sends sessions and trajectories to datasets in the account that owns a Hugging Face token.
type uploads struct{}

// RegisterUploads adds Hugging Face datasets to the places sessions and trajectories can be uploaded to.
func RegisterUploads(registry *sessions.Registry) {
	registry.Register(uploads{})
}

// Stores returns nil because icebath cannot continue a session from a dataset.
func (uploads) Stores() map[string]sessions.Store { return nil }

// tokens returns the upload field for the token that signs in to the Hub.
func tokens() sessions.UploadField {
	return sessions.UploadField{Key: tokenField, Title: "Write token", Secret: true, Need: true, Variables: huggingfaceconfig.TokenVariables,
		About: "Create a token with write access at https://huggingface.co/settings/tokens."}
}

// Destination implements sessions.Uploading.
func (uploads) Destination() sessions.Destination {
	return sessions.Destination{Name: huggingfaceconfig.Name, Title: huggingfaceconfig.Title,
		About: "A dataset in your account that the agent trace viewer opens", Kinds: []string{sessions.KindTrace, sessions.KindTrajectory},
		Fields: []sessions.UploadField{tokens(), {Key: publicField, Title: "Public dataset", Toggle: true,
			About: "Makes the dataset public when this upload creates it. It is private otherwise, and an existing dataset keeps its visibility."}}}
}

// Upload implements sessions.Uploading. It creates or opens the dataset for the file's kind and commits the file to it.
func (uploads) Upload(ctx context.Context, cfg *config.Config, sending sessions.Sending) (sessions.Sent, error) {
	hub := newHub(web.Client(cfg, 0, true), cfg.Getenv(huggingfaceconfig.EndpointEnv), sending.Values[tokenField])
	dataset := traceDataset
	if sending.Kind == sessions.KindTrajectory {
		dataset = trajectoryDataset
	}
	return hub.send(ctx, dataset, sending)
}

// Hide implements sessions.Hiding.
func (uploads) Hide(ctx context.Context, cfg *config.Config, sent sessions.Sent) error {
	hub := newHub(web.Client(cfg, 0, true), sent.Address, tokens().Saved(cfg))
	if hub.token == "" {
		return errors.New("Making the dataset private requires a Hugging Face token. Save a write-scoped token as " +
			huggingfaceconfig.TokenVariables[0] + " in the profile's keys file.")
	}
	if err := hub.call(ctx, "PUT", "/api/datasets/"+sent.Place+"/settings", map[string]any{"private": true}, nil); err != nil {
		return fmt.Errorf("Failed to make dataset %s private on Hugging Face: %s", sent.Place, strings.TrimSuffix(err.Error(), ".")+".")
	}
	return nil
}

// newHub returns a Hub client for endpoint, or for huggingface.co when endpoint is empty.
func newHub(client *http.Client, endpoint, token string) *hfClient {
	return &hfClient{client: client, token: strings.TrimSpace(token),
		endpoint: strings.TrimRight(cmp.Or(strings.TrimSpace(endpoint), "https://huggingface.co"), "/")}
}

// send creates or opens dataset in the token's account and commits sending to it.
func (h *hfClient) send(ctx context.Context, dataset string, sending sessions.Sending) (sessions.Sent, error) {
	var who struct {
		Name string `json:"name"`
	}
	if err := h.call(ctx, "GET", "/api/whoami-v2", nil, &who); err != nil {
		return sessions.Sent{}, errors.New("Hugging Face rejected your token. Verify it has write access and has not expired.")
	}
	if who.Name == "" {
		return sessions.Sent{}, errors.New("Hugging Face did not return a username for the token, so the upload was aborted.")
	}
	repo := who.Name + "/" + dataset
	visibility := "private"
	if sending.On(publicField) {
		visibility = "public"
	}
	if err := h.createRepo(ctx, who.Name, dataset, visibility); err != nil {
		if h.call(ctx, "GET", "/api/datasets/"+repo, nil, nil) != nil {
			return sessions.Sent{}, fmt.Errorf("Failed to create or open dataset %s: %s", repo, strings.TrimSuffix(err.Error(), ".")+".")
		}
	}
	skipped, err := h.upload(ctx, repo, sending.Path, sending.Summary, sending.Data)
	if err != nil {
		return sessions.Sent{}, errors.New("Hugging Face upload failed: " + strings.TrimSuffix(err.Error(), ".") + ".")
	}
	sent := sessions.Sent{Place: repo, Address: h.endpoint, Public: sending.On(publicField), Same: skipped}
	// Query visibility from the Hub because pre-existing datasets retain their original visibility.
	var info struct {
		Private bool `json:"private"`
	}
	if h.call(ctx, "GET", "/api/datasets/"+repo, nil, &info) == nil {
		sent.Public = !info.Private
	}
	if skipped {
		sent.Said = "The remote file on Hugging Face already matches, so the upload was skipped."
		return sent, nil
	}
	sent.Said = fmt.Sprintf("Uploaded to %s/datasets/%s/blob/main/%s.", h.endpoint, repo, sending.Path)
	if sending.Kind == sessions.KindTrace {
		sent.Said += fmt.Sprintf("\nView in the trace viewer at %s/datasets/%s.", h.endpoint, repo)
	}
	return sent, nil
}

// hfClient calls the Hugging Face Hub API using the configured bearer token and HTTP client.
type hfClient struct {
	client          *http.Client
	endpoint, token string
}

type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.code, strings.TrimSpace(e.body))
}

func (h *hfClient) call(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	return h.raw(ctx, method, h.endpoint+path, reader, "application/json", out)
}

func (h *hfClient) raw(ctx context.Context, method, url string, body io.Reader, contentType string, out any) error {
	request, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	request.Header.Set("authorization", "Bearer "+h.token)
	if body != nil {
		request.Header.Set("content-type", contentType)
	}
	response, err := h.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	if response.StatusCode >= 300 {
		return &statusError{code: response.StatusCode, body: string(data)}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// createRepo ensures the dataset repo exists, retrying transient 409 conflicts.
func (h *hfClient) createRepo(ctx context.Context, user, dataset, visibility string) error {
	for attempt := 0; ; attempt++ {
		err := h.call(ctx, "POST", "/api/repos/create", map[string]any{"name": dataset, "organization": user, "visibility": visibility, "type": "dataset"}, nil)
		var status *statusError
		if err == nil || errors.As(err, &status) && status.code == 409 && !strings.Contains(status.body, "conflicting operation is in progress") {
			return nil
		}
		if errors.As(err, &status) && status.code == 409 && attempt < 5 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << attempt):
			}
			continue
		}
		return err
	}
}

// upload commits data to repo at path, using LFS when requested by preupload and skipping if unchanged.
func (h *hfClient) upload(ctx context.Context, repo, path, summary string, data []byte) (bool, error) {
	sample := data[:min(len(data), 512)]
	var pre struct {
		Files []struct {
			Path         string `json:"path"`
			UploadMode   string `json:"uploadMode"`
			ShouldIgnore bool   `json:"shouldIgnore"`
			OID          string `json:"oid"`
		} `json:"files"`
	}
	if err := h.call(ctx, "POST", "/api/datasets/"+repo+"/preupload/main", map[string]any{"files": []map[string]any{{"path": path,
		"sample": base64.StdEncoding.EncodeToString(sample), "size": len(data)}}}, &pre); err != nil {
		return false, err
	}
	mode, remote := "regular", ""
	if len(pre.Files) > 0 {
		mode, remote = cmp.Or(pre.Files[0].UploadMode, "regular"), pre.Files[0].OID
	}
	digest := sha256.Sum256(data)
	oid := hex.EncodeToString(digest[:])
	if mode == "regular" {
		blob := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(data))), data...))
		if remote == hex.EncodeToString(blob[:]) {
			return true, nil
		}
	} else if remote == oid {
		return true, nil
	}
	if mode == "lfs" {
		if err := h.lfs(ctx, repo, oid, data); err != nil {
			return false, err
		}
	}
	var lines bytes.Buffer
	header, _ := json.Marshal(map[string]any{"key": "header", "value": map[string]any{"summary": summary, "description": ""}})
	lines.Write(append(header, '\n'))
	var file []byte
	if mode == "lfs" {
		file, _ = json.Marshal(map[string]any{"key": "lfsFile", "value": map[string]any{"path": path, "algo": "sha256", "oid": oid, "size": len(data)}})
	} else {
		file, _ = json.Marshal(map[string]any{"key": "file", "value": map[string]any{"content": base64.StdEncoding.EncodeToString(data), "path": path,
			"encoding": "base64"}})
	}
	lines.Write(append(file, '\n'))
	var commit struct {
		URL string `json:"commitUrl"`
		OID string `json:"commitOid"`
	}
	if err := h.raw(ctx, "POST", h.endpoint+"/api/datasets/"+repo+"/commit/main", &lines, "application/x-ndjson", &commit); err != nil {
		return false, err
	}
	if commit.URL == "" || commit.OID == "" {
		return false, errors.New("hub did not confirm the commit")
	}
	return false, nil
}

// lfs uploads file content via Git LFS before committing.
func (h *hfClient) lfs(ctx context.Context, repo, oid string, data []byte) error {
	var batch struct {
		Objects []struct {
			Actions map[string]struct {
				Href   string            `json:"href"`
				Header map[string]string `json:"header"`
			} `json:"actions"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"objects"`
	}
	request := map[string]any{"operation": "upload", "transfers": []string{"basic"}, "hash_algo": "sha256",
		"objects": []map[string]any{{"oid": oid, "size": len(data)}}}
	body, _ := json.Marshal(request)
	if err := h.raw(ctx, "POST", h.endpoint+"/datasets/"+repo+".git/info/lfs/objects/batch", bytes.NewReader(body), "application/vnd.git-lfs+json",
		&batch); err != nil {
		return err
	}
	if len(batch.Objects) == 0 {
		return nil
	}
	object := batch.Objects[0]
	if object.Error != nil {
		return errors.New(object.Error.Message)
	}
	if upload, ok := object.Actions["upload"]; ok {
		put, err := http.NewRequestWithContext(ctx, "PUT", h.onHub(upload.Href), bytes.NewReader(data))
		if err != nil {
			return err
		}
		for key, value := range upload.Header {
			put.Header.Set(key, value)
		}
		response, err := h.client.Do(put)
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode >= 300 {
			return fmt.Errorf("LFS upload returned HTTP %d", response.StatusCode)
		}
	}
	if verify, ok := object.Actions["verify"]; ok {
		// Verify requests carry the auth token, so restrict them to the endpoint's origin.
		href := h.onHub(verify.Href)
		if !httpx.SameBaseOrigin(h.endpoint, href) {
			return fmt.Errorf("Hugging Face returned a verify URL on %s, outside %s; refused to send token.",
				shownOrigin(href), h.endpoint)
		}
		body, _ := json.Marshal(map[string]any{"oid": oid, "size": len(data)})
		return h.raw(ctx, "POST", href, bytes.NewReader(body), "application/vnd.git-lfs+json", nil)
	}
	return nil
}

// Canonical Hugging Face Hub origins rewritten to h.endpoint for custom/proxy endpoints.
var defaultHubs = []string{"https://huggingface.co", "https://hub-ci.huggingface.co"}

// onHub rewrites default Hugging Face Hub origins in address to h.endpoint when using a custom endpoint.
func (h *hfClient) onHub(address string) string {
	if slices.Contains(defaultHubs, h.endpoint) {
		return address
	}
	for _, hub := range defaultHubs {
		address = strings.ReplaceAll(address, hub, h.endpoint)
	}
	return address
}

// shownOrigin returns scheme://host for error reporting, stripping credentials, path, and query parameters.
func shownOrigin(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Scheme + "://" + parsed.Host
	}
	return "an address without a host"
}
