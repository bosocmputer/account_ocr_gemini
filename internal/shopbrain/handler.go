package shopbrain

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
)

// Handlers exposes the brain to bcaccount. The graph can be read by shop members.
// Management, refresh and full exports require the shop owner.
type Handlers struct {
	Svc                 *Service
	Store               FeedbackStore // nil → feedback routes answer 503
	Tokens              MCPTokenStore // nil → MCP and its token routes answer 503
	Knowledge           KnowledgeStore
	ReadPostingAccounts func(context.Context, string, []string) ([]Account, error)
	DraftModel          func(context.Context, draftContext) (draftProposal, error)
	draftLimit          draftRateLimit
}

func bearer(c *gin.Context) string {
	h := c.GetHeader("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

// authorize writes the error response itself and returns the shopid on success.
func (h *Handlers) authorize(c *gin.Context) (string, bool) {
	shopID, _, ok := h.authorizeShop(c, true)
	return shopID, ok
}

func (h *Handlers) authorizeShop(c *gin.Context, ownerOnly bool) (string, bool, bool) {
	shopID := strings.TrimSpace(c.Query("shopid"))
	if shopID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "shopid is required"})
		return "", false, false
	}
	ctx, token := c.Request.Context(), bearer(c)
	err := h.Svc.Verifier.Verify(ctx, token, shopID)
	owner := err == nil
	if !ownerOnly && errors.Is(err, ErrNotOwner) {
		if verifier, ok := h.Svc.Verifier.(interface {
			VerifyMember(context.Context, string, string) error
		}); ok {
			err = verifier.VerifyMember(ctx, token, shopID)
		}
	}
	switch {
	case err == nil:
		return shopID, owner, true
	case errors.Is(err, ErrUnauthorized):
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "error": "unauthorized"})
	case errors.Is(err, ErrNotOwner):
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "owner_only", "message": "เฉพาะเจ้าของร้านเท่านั้น"})
	case errors.Is(err, ErrNotMember):
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "shop_member_only", "message": "เฉพาะสมาชิกของกิจการนี้เท่านั้น"})
	case errors.Is(err, ErrNotConfigured):
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "not_configured", "message": "ยังไม่ได้ตั้งค่าการตรวจสิทธิ์ (MAIN_API_URL)"})
	default:
		log.Printf("[shop-brain] verify owner failed for shop %s: %v", shopID, err)
		c.JSON(http.StatusBadGateway, gin.H{"success": false, "error": "verify_failed", "message": "ตรวจสิทธิ์กับระบบหลักไม่สำเร็จ ลองใหม่อีกครั้ง"})
	}
	return "", false, false
}

func (h *Handlers) brain(c *gin.Context, shopID string) (*Brain, bool) {
	b, err := h.Svc.Brain(c.Request.Context(), shopID, c.Query("refresh") == "1")
	if err != nil {
		log.Printf("[shop-brain] build failed for shop %s: %v", shopID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "build_failed", "message": "สร้างสมองร้านไม่สำเร็จ"})
		return nil, false
	}
	return b, true
}

// GetShopBrain handles GET /shop-brain?shopid=&refresh=1 — the page view.
// The per-journal hash index (large, only needed for diffs) is left out.
func (h *Handlers) GetShopBrain(c *gin.Context) {
	shopID, owner, ok := h.authorizeShop(c, c.Query("refresh") == "1")
	if !ok {
		return
	}
	b, ok := h.brain(c, shopID)
	if !ok {
		return
	}
	if !owner {
		c.JSON(http.StatusOK, gin.H{"success": true, "data": graphView(b), "permissions": gin.H{"manage": false}})
		return
	}
	view := *b
	view.Index = nil
	view.Diff = nil
	c.JSON(http.StatusOK, gin.H{"success": true, "data": &view, "permissions": gin.H{"manage": true}})
}

func graphView(b *Brain) gin.H {
	formats := make([]gin.H, 0, len(b.Master.Templates))
	for _, format := range b.Master.Templates {
		formats = append(formats, gin.H{"doccode": format.DocCode, "docformat": format.DocFormat, "description": format.Description})
	}
	patterns := make([]Pattern, 0, len(b.Patterns))
	for _, pattern := range b.Patterns {
		p := *pattern
		p.Others, p.Changes = nil, nil
		if p.Winner != nil {
			winner := *p.Winner
			winner.ExampleImages = nil
			p.Winner = &winner
		}
		patterns = append(patterns, p)
	}
	return gin.H{
		"generated_at": b.GeneratedAt,
		"master": gin.H{
			"shop":            gin.H{"shopid": b.Master.Shop.ShopID, "name": b.Master.Shop.Name},
			"chartofaccounts": b.Master.Accounts,
			"documentformats": formats,
		},
		"usage":    gin.H{"accounts": b.Usage.Accounts, "docformats": b.Usage.DocFormat, "parties": b.Usage.Parties},
		"patterns": patterns,
	}
}

// ExportShopBrain handles GET /shop-brain/export?shopid=&format=json|vault.
func (h *Handlers) ExportShopBrain(c *gin.Context) {
	shopID, ok := h.authorize(c)
	if !ok {
		return
	}
	b, ok := h.brain(c, shopID)
	if !ok {
		return
	}
	stamp := b.GeneratedAt.Format("20060102-1504")
	switch c.DefaultQuery("format", "json") {
	case "json":
		data, err := json.MarshalIndent(b, "", "  ")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
			return
		}
		c.Header("Content-Disposition", `attachment; filename="shop-brain-`+shopID+"-"+stamp+`.json"`)
		c.Data(http.StatusOK, "application/json; charset=utf-8", data)
	case "vault":
		data, err := vaultZip(b)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
			return
		}
		c.Header("Content-Disposition", `attachment; filename="shop-brain-`+shopID+"-"+stamp+`.zip"`)
		c.Data(http.StatusOK, "application/zip", data)
	default:
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "format must be json or vault"})
	}
}

func vaultZip(b *Brain) ([]byte, error) {
	files := renderVault(b)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.Create("shop-brain/" + strings.ReplaceAll(n, "\\", "/"))
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(files[n])); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
