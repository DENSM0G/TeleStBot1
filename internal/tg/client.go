package tg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type Client struct {
	token      string
	apiBase    string
	fileBase   string
	httpClient *http.Client
	pollClient *http.Client
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Result      json.RawMessage `json:"result"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

type Message struct {
	MessageID int64    `json:"message_id"`
	From      *User    `json:"from"`
	Chat      Chat     `json:"chat"`
	Text      string   `json:"text"`
	Caption   string   `json:"caption"`
	Sticker   *Sticker `json:"sticker"`
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

type Chat struct {
	ID int64 `json:"id"`
}

type Sticker struct {
	FileID     string `json:"file_id"`
	IsAnimated bool   `json:"is_animated"`
	IsVideo    bool   `json:"is_video"`
	SetName    string `json:"set_name"`
	Emoji      string `json:"emoji"`
}

type StickerSet struct {
	Name        string    `json:"name"`
	Title       string    `json:"title"`
	StickerType string    `json:"sticker_type"`
	Stickers    []Sticker `json:"stickers"`
}

type FileInfo struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
	FilePath string `json:"file_path"`
}

func NewClient(token, proxyURL string) (*Client, error) {
	transport := &http.Transport{
		MaxIdleConns:        16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		Proxy:               http.ProxyFromEnvironment,
	}

	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("invalid PROXY_URL: %w", err)
		}
		transport.Proxy = http.ProxyURL(u)
	}

	return &Client{
		token:    token,
		apiBase:  "https://api.telegram.org/bot" + token + "/",
		fileBase: "https://api.telegram.org/file/bot" + token + "/",
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   5 * time.Minute,
		},
		pollClient: &http.Client{
			Transport: transport,
			Timeout:   70 * time.Second,
		},
	}, nil
}

func (c *Client) DropPendingUpdates(ctx context.Context) (int64, error) {
	updates, err := c.GetUpdates(ctx, -1, 0)
	if err != nil {
		return 0, err
	}
	if len(updates) == 0 {
		return 0, nil
	}
	return updates[len(updates)-1].UpdateID + 1, nil
}

func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	params := url.Values{}
	if offset != 0 {
		params.Set("offset", strconv.FormatInt(offset, 10))
	}
	params.Set("timeout", strconv.Itoa(timeoutSec))
	params.Set("allowed_updates", `["message"]`)

	var updates []Update
	err := c.doJSON(ctx, c.pollClient, "getUpdates", params, &updates)
	return updates, err
}

func (c *Client) GetStickerSet(ctx context.Context, name string) (*StickerSet, error) {
	params := url.Values{"name": {name}}
	var set StickerSet
	if err := c.doJSON(ctx, c.httpClient, "getStickerSet", params, &set); err != nil {
		return nil, err
	}
	return &set, nil
}

func (c *Client) GetFile(ctx context.Context, fileID string) (*FileInfo, error) {
	params := url.Values{"file_id": {fileID}}
	var fi FileInfo
	if err := c.doJSON(ctx, c.httpClient, "getFile", params, &fi); err != nil {
		return nil, err
	}
	return &fi, nil
}

func (c *Client) DownloadFile(ctx context.Context, filePath, dstPath string) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fileBase+filePath, nil)
		if err != nil {
			return err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if !sleepCtx(ctx, time.Duration(attempt+1)*2*time.Second) {
				return ctx.Err()
			}
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			_ = resp.Body.Close()
			if !sleepCtx(ctx, 5*time.Second) {
				return ctx.Err()
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return fmt.Errorf("download %s: HTTP %d", filePath, resp.StatusCode)
		}

		out, err := os.Create(dstPath)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		_, copyErr := io.Copy(out, resp.Body)
		closeErr := out.Close()
		_ = resp.Body.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	return lastErr
}

func (c *Client) SendMessage(ctx context.Context, chatID int64, text string) (*Message, error) {
	params := url.Values{
		"chat_id": {strconv.FormatInt(chatID, 10)},
		"text":    {text},
	}
	var msg Message
	if err := c.doJSON(ctx, c.httpClient, "sendMessage", params, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

func (c *Client) EditMessageText(ctx context.Context, chatID, messageID int64, text string) error {
	params := url.Values{
		"chat_id":    {strconv.FormatInt(chatID, 10)},
		"message_id": {strconv.FormatInt(messageID, 10)},
		"text":       {text},
	}
	var ignored json.RawMessage
	return c.doJSON(ctx, c.httpClient, "editMessageText", params, &ignored)
}

func (c *Client) SendDocument(ctx context.Context, chatID int64, filePath, uploadName, caption string) error {
	for attempt := 0; attempt < 4; attempt++ {
		retryAfter, err := c.sendDocumentOnce(ctx, chatID, filePath, uploadName, caption)
		if err == nil {
			return nil
		}
		if retryAfter > 0 {
			if !sleepCtx(ctx, time.Duration(retryAfter+1)*time.Second) {
				return ctx.Err()
			}
			continue
		}
		return err
	}
	return errors.New("sendDocument exceeded retry attempts")
}

func (c *Client) sendDocumentOnce(ctx context.Context, chatID int64, filePath, uploadName, caption string) (int, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	go func() {
		defer pw.Close()
		defer mw.Close()

		if err := mw.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if caption != "" {
			if err := mw.WriteField("caption", caption); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		if uploadName == "" {
			uploadName = filepath.Base(filePath)
		}
		part, err := mw.CreateFormFile("document", uploadName)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"sendDocument", pr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}

	var ar apiResponse
	if err := json.Unmarshal(body, &ar); err != nil {
		return 0, fmt.Errorf("telegram sendDocument invalid json (HTTP %d): %w", resp.StatusCode, err)
	}
	if !ar.OK {
		if ar.ErrorCode == http.StatusTooManyRequests && ar.Parameters != nil && ar.Parameters.RetryAfter > 0 {
			return ar.Parameters.RetryAfter, fmt.Errorf("rate limited: %s", ar.Description)
		}
		return 0, fmt.Errorf("telegram sendDocument error %d: %s", ar.ErrorCode, ar.Description)
	}
	return 0, nil
}

func (c *Client) doJSON(ctx context.Context, hc *http.Client, method string, params url.Values, out any) error {
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequestWithContext(
			ctx,
			http.MethodPost,
			c.apiBase+method,
			bytes.NewBufferString(params.Encode()),
		)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt < 3 && sleepCtx(ctx, time.Duration(attempt+1)*2*time.Second) {
				continue
			}
			return err
		}

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}

		var ar apiResponse
		if err := json.Unmarshal(body, &ar); err != nil {
			return fmt.Errorf("telegram %s invalid json (HTTP %d): %w", method, resp.StatusCode, err)
		}
		if !ar.OK {
			if ar.ErrorCode == http.StatusTooManyRequests && ar.Parameters != nil && ar.Parameters.RetryAfter > 0 {
				if !sleepCtx(ctx, time.Duration(ar.Parameters.RetryAfter+1)*time.Second) {
					return ctx.Err()
				}
				continue
			}
			return fmt.Errorf("telegram %s error %d: %s", method, ar.ErrorCode, ar.Description)
		}
		if out != nil {
			if err := json.Unmarshal(ar.Result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	}
	return fmt.Errorf("telegram %s exceeded retries", method)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
