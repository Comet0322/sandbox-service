package execd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
)

func (c *Client) Download(ctx context.Context, base, ticket, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/files/download?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(TicketHeader, ticket)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("execd download: HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (c *Client) Upload(ctx context.Context, base, ticket, path string, data io.Reader) error {
	reader, writer := io.Pipe()
	defer reader.Close()
	form := multipart.NewWriter(writer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/files/upload", reader)
	if err != nil {
		return err
	}
	req.Header.Set(TicketHeader, ticket)
	req.Header.Set("Content-Type", form.FormDataContentType())

	go func() {
		writer.CloseWithError(writeUpload(form, path, data))
	}()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("execd upload: HTTP %d", resp.StatusCode)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return err
}

func writeUpload(form *multipart.Writer, path string, data io.Reader) error {
	meta, err := form.CreateFormFile("metadata", "metadata.json")
	if err != nil {
		return err
	}
	if err := json.NewEncoder(meta).Encode(map[string]any{"path": path, "mode": 600}); err != nil {
		return err
	}
	part, err := form.CreateFormFile("file", "snapshot.tar.zst")
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, data); err != nil {
		return err
	}
	return form.Close()
}
