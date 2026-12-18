package doctor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/media"
)

func objectStoreMediaConfig(endpoint string) MediaConfig {
	return MediaConfig{
		Enabled: true,
		Backend: "object",
		ObjectStore: media.ObjectStoreConfig{
			Endpoint:     endpoint,
			Bucket:       "doctor-media",
			Region:       "us-east-1",
			Prefix:       "doctor-media",
			AccessKey:    "DOCTOR_ACCESS_SECRET",
			SecretKey:    "DOCTOR_SECRET_SECRET",
			SessionToken: "DOCTOR_SESSION_SECRET",
		},
	}
}

func TestDoctorMediaBackendOfflineAndOnline(t *testing.T) {
	t.Run("disabled skips", func(t *testing.T) {
		in := baseInput(t)
		check := findCheck(t, Run(context.Background(), in), "media-backend")
		if check.Status != StatusSkip {
			t.Fatalf("media-backend = %+v", check)
		}
	})

	t.Run("local backend no probe", func(t *testing.T) {
		in := baseInput(t)
		in.Config.Media = MediaConfig{Enabled: true, Backend: "local"}
		check := findCheck(t, Run(context.Background(), in), "media-backend")
		if check.Status != StatusPass || !strings.Contains(check.Message, "local") {
			t.Fatalf("media-backend = %+v", check)
		}
	})

	t.Run("offline object config makes no network request", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		in := baseInput(t)
		in.Config.Media = objectStoreMediaConfig(server.URL)
		check := findCheck(t, Run(context.Background(), in), "media-backend")
		if check.Status != StatusPass || !strings.Contains(check.Message, "offline") {
			t.Fatalf("media-backend = %+v", check)
		}
		if requests.Load() != 0 {
			t.Fatalf("offline doctor performed %d network requests", requests.Load())
		}
	})

	t.Run("offline invalid config fails safely", func(t *testing.T) {
		const endpoint = "http://s3.example.com"
		in := baseInput(t)
		in.Config.Media = objectStoreMediaConfig(endpoint)
		report := Run(context.Background(), in)
		check := findCheck(t, report, "media-backend")
		if check.Status != StatusFail {
			t.Fatalf("media-backend = %+v", check)
		}
		raw, err := jsonx.Marshal(report)
		if err != nil {
			t.Fatalf("Marshal report: %v", err)
		}
		text := string(raw)
		for _, secret := range []string{"DOCTOR_ACCESS_SECRET", "DOCTOR_SECRET_SECRET", "DOCTOR_SESSION_SECRET", endpoint} {
			if strings.Contains(text, secret) {
				t.Fatalf("offline report leaked %q: %s", secret, text)
			}
		}
	})

	t.Run("config projection error fails safely", func(t *testing.T) {
		in := baseInput(t)
		in.Config.Media = MediaConfig{Enabled: true, Backend: "object", ConfigErr: "config: media.object_store.secret_key_file is empty"}
		check := findCheck(t, Run(context.Background(), in), "media-backend")
		if check.Status != StatusFail || !strings.Contains(check.Message, "secret_key_file") {
			t.Fatalf("media-backend = %+v", check)
		}
	})

	t.Run("online health success and details redacted", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Method != http.MethodHead || r.URL.Path != "/doctor-media" {
				t.Errorf("unexpected probe request %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		endpoint := server.URL
		in := baseInput(t)
		in.Online = true
		in.Config.Media = objectStoreMediaConfig(endpoint)
		report := Run(context.Background(), in)
		check := findCheck(t, report, "media-backend")
		if check.Status != StatusPass {
			t.Fatalf("media-backend = %+v", check)
		}
		if requests.Load() != 1 {
			t.Fatalf("online probe requests = %d, want 1", requests.Load())
		}
		if check.Details["bucket"] != "doctor-media" || check.Details["tls"] != false {
			t.Fatalf("details = %+v", check.Details)
		}
		raw, _ := jsonx.Marshal(report)
		text := string(raw)
		for _, secret := range []string{"DOCTOR_ACCESS_SECRET", "DOCTOR_SECRET_SECRET", "DOCTOR_SESSION_SECRET", endpoint} {
			if strings.Contains(text, secret) {
				t.Fatalf("online report leaked %q: %s", secret, text)
			}
		}
	})

	t.Run("online auth failure classified", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()
		in := baseInput(t)
		in.Online = true
		in.Config.Media = objectStoreMediaConfig(server.URL)
		report := Run(context.Background(), in)
		check := findCheck(t, report, "media-backend")
		if check.Status != StatusFail || check.Details["failure"] != "auth" || !strings.Contains(check.Hint, "credentials") {
			t.Fatalf("media-backend = %+v", check)
		}
		raw, _ := jsonx.Marshal(report)
		if strings.Contains(string(raw), "DOCTOR_ACCESS_SECRET") || strings.Contains(string(raw), server.URL) {
			t.Fatalf("auth failure leaked secrets: %s", raw)
		}
	})

	t.Run("online missing bucket and server errors classified", func(t *testing.T) {
		for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			in := baseInput(t)
			in.Online = true
			in.Config.Media = objectStoreMediaConfig(server.URL)
			report := Run(context.Background(), in)
			check := findCheck(t, report, "media-backend")
			server.Close()
			if check.Status != StatusFail {
				t.Fatalf("status %d media-backend = %+v", status, check)
			}
			if strings.Contains(check.Message, server.URL) {
				t.Fatalf("error leaked endpoint: %+v", check)
			}
		}
	})
}

func TestDoctorMediaSecretsCollected(t *testing.T) {
	cfg := &Config{Media: objectStoreMediaConfig("https://s3.example.com")}
	secrets := collectSecrets(cfg)
	for _, want := range []string{
		"DOCTOR_ACCESS_SECRET", "DOCTOR_SECRET_SECRET", "DOCTOR_SESSION_SECRET", "https://s3.example.com",
	} {
		found := slices.Contains(secrets, want)
		if !found {
			t.Fatalf("collectSecrets missing %q: %v", want, secrets)
		}
	}
	redacted := newRedactor(secrets).redact("endpoint=https://s3.example.com access=DOCTOR_ACCESS_SECRET")
	if strings.Contains(redacted, "s3.example.com") || strings.Contains(redacted, "DOCTOR_ACCESS_SECRET") {
		t.Fatalf("redactor leaked: %s", redacted)
	}
}
