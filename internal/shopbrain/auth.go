package shopbrain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/propagation"
)

// RoleOwner is the shop role the main API returns for the shop's owner
// (bcaccount labels 0 User, 1 Admin, 2 Owner — ShopUsers.vue getRoleLabel).
const RoleOwner = 2

var (
	ErrUnauthorized  = errors.New("token missing, invalid or expired")
	ErrNotOwner      = errors.New("only the shop owner can open the shop brain")
	ErrNotMember     = errors.New("user cannot access the shop")
	ErrNotConfigured = errors.New("MAIN_API_URL is not configured")
)

// OwnerVerifier asks the main API, with the caller's own token, whether the
// caller owns a shop. The shopid sent by the browser is never trusted on its
// own: GET /list-shop only lists shops that token can access, with its role.
type OwnerVerifier struct {
	BaseURL string
	Client  *http.Client
	TTL     time.Duration

	mu        sync.Mutex
	cache     map[string]verdict
	usernames map[[32]byte]cachedUsername
}

type verdict struct {
	role int
	err  error
	at   time.Time
}

func NewOwnerVerifier(baseURL string) *OwnerVerifier {
	return &OwnerVerifier{BaseURL: baseURL, Client: &http.Client{Timeout: 10 * time.Second}, TTL: 5 * time.Minute, cache: map[string]verdict{}}
}

type listShopResponse struct {
	Success bool `json:"success"`
	Data    []struct {
		ShopID string `json:"shopid"`
		Role   int    `json:"role"`
	} `json:"data"`
	Pagination struct {
		TotalPage int `json:"totalPage"`
	} `json:"pagination"`
}

// Verify returns nil when the token's user is the owner of shopID,
// ErrUnauthorized for a bad token, ErrNotOwner otherwise. Only definite
// answers are cached (keyed by a hash of the token, never the token itself).
func (v *OwnerVerifier) Verify(ctx context.Context, token, shopID string) error {
	role, err := v.shopRole(ctx, token, shopID)
	if errors.Is(err, ErrNotMember) || (err == nil && role != RoleOwner) {
		return ErrNotOwner
	}
	return err
}

// VerifyMember checks only the caller's access to the requested shop.
func (v *OwnerVerifier) VerifyMember(ctx context.Context, token, shopID string) error {
	_, err := v.shopRole(ctx, token, shopID)
	return err
}

func (v *OwnerVerifier) shopRole(ctx context.Context, token, shopID string) (int, error) {
	if strings.TrimSpace(v.BaseURL) == "" {
		return 0, ErrNotConfigured
	}
	if token == "" || shopID == "" {
		return 0, ErrUnauthorized
	}
	h := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(h[:]) + "|" + shopID

	v.mu.Lock()
	if c, ok := v.cache[key]; ok && time.Since(c.at) < v.TTL {
		v.mu.Unlock()
		return c.role, c.err
	}
	v.mu.Unlock()

	role, err := v.ask(ctx, token, shopID)
	if err == nil || errors.Is(err, ErrNotMember) || errors.Is(err, ErrUnauthorized) {
		v.mu.Lock()
		v.cache[key] = verdict{role: role, err: err, at: time.Now()}
		v.mu.Unlock()
	}
	return role, err
}

func (v *OwnerVerifier) ask(ctx context.Context, token, shopID string) (int, error) {
	base := strings.TrimRight(v.BaseURL, "/")
	for page := 1; page <= 50; page++ {
		u := fmt.Sprintf("%s/list-shop?page=%d&limit=100", base, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		propagateTraceParent(req)
		resp, err := v.Client.Do(req)
		if err != nil {
			return 0, fmt.Errorf("main API unreachable: %w", redactURL(err))
		}
		var body listShopResponse
		decodeErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return 0, ErrUnauthorized
		case resp.StatusCode != http.StatusOK:
			return 0, fmt.Errorf("main API list-shop answered %d", resp.StatusCode)
		case decodeErr != nil:
			return 0, fmt.Errorf("main API list-shop: %w", decodeErr)
		case !body.Success:
			return 0, ErrUnauthorized
		}
		for _, s := range body.Data {
			if s.ShopID == shopID {
				return s.Role, nil
			}
		}
		if len(body.Data) == 0 || page >= body.Pagination.TotalPage {
			return 0, ErrNotMember
		}
	}
	return 0, ErrNotMember
}

// redactURL keeps the transport error but drops the URL query from it.
func redactURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

type cachedUsername struct {
	name string
	at   time.Time
}

func (v *OwnerVerifier) username(ctx context.Context, token string) string {
	name, err := v.AuditUsername(ctx, token)
	if err != nil {
		return "unknown"
	}
	return name
}

// AuditUsername resolves the actor for an already authorized request.
func (v *OwnerVerifier) AuditUsername(ctx context.Context, token string) (string, error) {
	unavailable := errors.New("main API profile unavailable")
	key := sha256.Sum256([]byte(token))
	v.mu.Lock()
	cached, ok := v.usernames[key]
	v.mu.Unlock()
	if ok && time.Since(cached.at) < v.TTL {
		return cached.name, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(v.BaseURL, "/")+"/profile", nil)
	if err != nil {
		return "", unavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	propagateTraceParent(req)
	resp, err := v.Client.Do(req)
	if err != nil {
		return "", unavailable
	}
	defer resp.Body.Close()
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			Username string `json:"username"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil || !body.Success || strings.TrimSpace(body.Data.Username) == "" {
		return "", unavailable
	}
	name := strings.TrimSpace(body.Data.Username)
	if len(name) > 256 {
		return "", unavailable
	}
	v.mu.Lock()
	if v.usernames == nil {
		v.usernames = map[[32]byte]cachedUsername{}
	}
	v.usernames[key] = cachedUsername{name: name, at: time.Now()}
	v.mu.Unlock()
	return name, nil
}

func propagateTraceParent(req *http.Request) {
	h := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(req.Context(), h)
	if parent := h.Get("traceparent"); parent != "" {
		req.Header.Set("traceparent", parent)
	}
}
