package gdrive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"

	"remote-control-daemon/internal/config"
)

// AuthorizeInteractive runs a one-time OAuth 2.0 loopback browser authorization
// flow, stores the resulting refresh token in cfg.GDriveTokenFile, and verifies/creates
// the Google Drive messaging folder hierarchy.
func AuthorizeInteractive(ctx context.Context, cfg *config.Config, out io.Writer) error {
	if cfg.GDriveCredentialsFile == "" {
		return errors.New("GDRIVE_CREDENTIALS_FILE is empty")
	}
	if cfg.GDriveTokenFile == "" {
		return errors.New("GDRIVE_TOKEN_FILE is empty")
	}

	credBytes, err := os.ReadFile(cfg.GDriveCredentialsFile)
	if err != nil {
		return fmt.Errorf("read Google Drive credentials %q: %w", cfg.GDriveCredentialsFile, err)
	}

	oauthCfg, err := google.ConfigFromJSON(credBytes, drive.DriveScope)
	if err != nil {
		return fmt.Errorf("parse OAuth client credentials %q: %w", cfg.GDriveCredentialsFile, err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen loopback callback: %w", err)
	}
	defer ln.Close()

	port := ln.Addr().(*net.TCPAddr).Port
	oauthCfg.RedirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	state, err := randomStateHex(24)
	if err != nil {
		return fmt.Errorf("generate OAuth state: %w", err)
	}

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state {
			http.Error(w, "Invalid OAuth state", http.StatusBadRequest)
			select {
			case errCh <- errors.New("OAuth callback state mismatch"):
			default:
			}
			return
		}
		if errParam := q.Get("error"); errParam != "" {
			http.Error(w, "Authorization denied: "+errParam, http.StatusBadRequest)
			select {
			case errCh <- fmt.Errorf("authorization denied: %s", errParam):
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "Missing authorization code", http.StatusBadRequest)
			select {
			case errCh <- errors.New("missing authorization code in callback"):
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h2>RemoteControlDaemon authorized.</h2><p>You may close this window and return to the terminal.</p></body></html>")
		select {
		case codeCh <- code:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			select {
			case errCh <- serveErr:
			default:
			}
		}
	}()
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
	}()

	authURL := oauthCfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce)
	fmt.Fprintln(out, "Opening browser for Google Drive authorization...")
	fmt.Fprintf(out, "If the browser does not open automatically, visit this URL:\n\n%s\n\n", authURL)
	_ = openBrowser(authURL)

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	var code string
	select {
	case code = <-codeCh:
	case cbErr := <-errCh:
		return cbErr
	case <-waitCtx.Done():
		return fmt.Errorf("timed out waiting for Google Drive OAuth callback: %w", waitCtx.Err())
	}

	tok, err := oauthCfg.Exchange(ctx, code)
	if err != nil {
		return fmt.Errorf("exchange authorization code: %w", err)
	}
	if tok.RefreshToken == "" {
		return errors.New("Google did not return a refresh_token; revoke previous app access at https://myaccount.google.com/permissions and re-run gdrive-auth")
	}

	if err := saveTokenAtomic(cfg.GDriveTokenFile, tok); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved OAuth token to %s\n", cfg.GDriveTokenFile)

	syncer, err := NewSyncer(ctx, cfg, log.New(io.Discard, "", 0))
	if err != nil {
		return fmt.Errorf("initialize Drive folders after auth: %w", err)
	}
	defer syncer.Close()

	ids := syncer.FolderIDs()
	fmt.Fprintln(out, "Google Drive messaging folders verified:")
	fmt.Fprintf(out, "  GDRIVE_FOLDER_ID=%s\n", ids.Root)
	fmt.Fprintf(out, "  host (%s)=%s\n", cfg.ComputerName, ids.Host)
	fmt.Fprintf(out, "  host URL=https://drive.google.com/drive/folders/%s\n", ids.Host)
	fmt.Fprintf(out, "  inbox=%s\n", ids.Inbox)
	fmt.Fprintf(out, "  processing=%s\n", ids.Processing)
	fmt.Fprintf(out, "  completed=%s\n", ids.Completed)
	fmt.Fprintf(out, "  archive=%s\n", ids.Archive)
	fmt.Fprintf(out, "  scratchpad=%s\n", ids.Scratchpad)
	fmt.Fprintf(out, "  artifacts=%s\n", ids.Artifacts)
	return nil
}

// NewDriveService creates an authenticated *drive.Service using stored OAuth credentials
// and token, automatically persisting refreshed tokens to tokenPath.
func NewDriveService(ctx context.Context, credsPath, tokenPath string) (*drive.Service, error) {
	credBytes, err := os.ReadFile(credsPath)
	if err != nil {
		return nil, fmt.Errorf("read Google Drive credentials %q: %w", credsPath, err)
	}
	oauthCfg, err := google.ConfigFromJSON(credBytes, drive.DriveScope)
	if err != nil {
		return nil, fmt.Errorf("parse OAuth client credentials %q: %w", credsPath, err)
	}

	tokBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("Google Drive token file %q not found; run 'rcdaemon gdrive-auth' first", tokenPath)
		}
		return nil, fmt.Errorf("read Google Drive token %q: %w", tokenPath, err)
	}

	var tok oauth2.Token
	if err := json.Unmarshal(tokBytes, &tok); err != nil {
		return nil, fmt.Errorf("parse Google Drive token %q: %w", tokenPath, err)
	}

	baseTS := oauthCfg.TokenSource(ctx, &tok)
	ts := newPersistingTokenSource(baseTS, tokenPath, &tok)

	srv, err := drive.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("create Google Drive service: %w", err)
	}
	return srv, nil
}

type persistingTokenSource struct {
	mu          sync.Mutex
	base        oauth2.TokenSource
	tokenPath   string
	lastAccess  string
	lastRefresh string
	lastExpiry  time.Time
}

func newPersistingTokenSource(base oauth2.TokenSource, tokenPath string, initial *oauth2.Token) *persistingTokenSource {
	p := &persistingTokenSource{
		base:      base,
		tokenPath: tokenPath,
	}
	if initial != nil {
		p.lastAccess = initial.AccessToken
		p.lastRefresh = initial.RefreshToken
		p.lastExpiry = initial.Expiry
	}
	return p
}

func (p *persistingTokenSource) Token() (*oauth2.Token, error) {
	tok, err := p.base.Token()
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if tok.RefreshToken == "" && p.lastRefresh != "" {
		tok.RefreshToken = p.lastRefresh
	}
	if tok.AccessToken != p.lastAccess || tok.RefreshToken != p.lastRefresh || !tok.Expiry.Equal(p.lastExpiry) {
		if saveErr := saveTokenAtomic(p.tokenPath, tok); saveErr == nil {
			p.lastAccess = tok.AccessToken
			p.lastRefresh = tok.RefreshToken
			p.lastExpiry = tok.Expiry
		}
	}
	return tok, nil
}

func saveTokenAtomic(path string, tok *oauth2.Token) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create token directory for %q: %w", path, err)
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal token: %w", err)
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp token %q: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write temp token %q: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync temp token %q: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close temp token %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp token %q -> %q: %w", tmp, path, err)
	}
	return nil
}

func randomStateHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func openBrowser(rawURL string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	case "darwin":
		return exec.Command("open", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}
