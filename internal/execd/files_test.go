package execd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUploadSendsExecdFileMetadata(t *testing.T) {
	const name = "/tmp/snapshot.tar.zst"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := func() error {
			if r.Method != http.MethodPost || r.URL.Path != "/files/upload" || r.Header.Get(TicketHeader) != "test-ticket" {
				return fmt.Errorf("unexpected execd request")
			}
			if err := r.ParseMultipartForm(1024); err != nil {
				return err
			}
			meta, _, err := r.FormFile("metadata")
			if err != nil {
				return err
			}
			defer meta.Close()
			var metadata struct {
				Path string
				Mode int
			}
			if err := json.NewDecoder(meta).Decode(&metadata); err != nil {
				return err
			}
			// Execd parses the decimal representation of Mode as octal.
			if metadata.Path != name || metadata.Mode != 600 {
				return fmt.Errorf("incorrect archive metadata: %+v", metadata)
			}
			file, _, err := r.FormFile("file")
			if err != nil {
				return err
			}
			defer file.Close()
			b, err := io.ReadAll(file)
			if err != nil || string(b) != "archive" {
				return fmt.Errorf("incorrect archive content: %q, %v", b, err)
			}
			return nil
		}()
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	if err := New().Upload(context.Background(), server.URL, "test-ticket", name, strings.NewReader("archive")); err != nil {
		t.Fatal(err)
	}
}
