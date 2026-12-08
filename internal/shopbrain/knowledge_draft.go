package shopbrain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bosocmputer/account_ocr_gemini/configs"
	"github.com/gin-gonic/gin"
	"github.com/google/generative-ai-go/genai"
	"golang.org/x/time/rate"
	"google.golang.org/api/option"
)

type draftProposal struct {
	Kind        string        `json:"kind"`
	Data        KnowledgeData `json:"data"`
	Question    string        `json:"question"`
	ReplaceFrom string        `json:"replace_from"`
	ReplaceTo   string        `json:"replace_to"`
}

type knowledgeDraft struct {
	Kind     string          `json:"kind,omitempty"`
	Data     *KnowledgeData  `json:"data,omitempty"`
	Question string          `json:"question,omitempty"`
	Before   []KnowledgeLine `json:"before,omitempty"`
}

type draftParty struct {
	Code, Name, Kind string
}

type draftContext struct {
	Request            string `json:"-"`
	Today              string
	Accounts           []CodeName
	HistoricalAccounts []CodeName `json:",omitempty"`
	Parties            []draftParty
	Formats            []CodeName
}

const maxDraftRunes = 1200

type draftRateLimit struct {
	once   sync.Once
	bucket *rate.Limiter
}

func (l *draftRateLimit) allow() bool {
	l.once.Do(func() { l.bucket = rate.NewLimiter(rate.Every(5*time.Second), 2) })
	return l.bucket.Allow()
}

func (h *Handlers) GenerateShopKnowledgeDraft(c *gin.Context) {
	shopID, ok := h.authorizeKnowledge(c)
	if !ok {
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10)
	if err := c.ShouldBindJSON(&in); err != nil {
		knowledgeError(c, http.StatusBadRequest, "ข้อความมีรูปแบบหรือขนาดไม่ถูกต้อง")
		return
	}
	in.Text = strings.TrimSpace(in.Text)
	if in.Text == "" || utf8.RuneCountInString(in.Text) > maxDraftRunes {
		knowledgeError(c, http.StatusBadRequest, "กรุณาระบุสิ่งที่ต้องการให้สมองจำ ความยาวไม่เกิน 1,200 ตัวอักษร")
		return
	}
	if h.DraftModel == nil {
		knowledgeError(c, http.StatusServiceUnavailable, "ระบบสร้างร่างด้วย AI ยังไม่พร้อม")
		return
	}
	if !h.draftLimit.allow() {
		knowledgeError(c, http.StatusTooManyRequests, "มีคำขอสร้างร่างต่อเนื่อง กรุณารอสักครู่แล้วลองใหม่")
		return
	}
	b, ok := h.brain(c, shopID)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 35*time.Second)
	defer cancel()
	proposal, err := h.DraftModel(ctx, b.knowledgeDraftContext(in.Text))
	if err != nil {
		// 503, not 502: a proxy in front (Cloudflare/Caddy) replaces 502 with
		// its own page without CORS headers, so the page never sees the message
		log.Printf("shopbrain: knowledge draft failed for shop %s: %s", shopID, redactAPIKey(err.Error()))
		knowledgeError(c, http.StatusServiceUnavailable, "สร้างร่างด้วย AI ไม่สำเร็จ กรุณาลองใหม่หรือเพิ่มความรู้ด้วยฟอร์ม")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": b.prepareKnowledgeDraft(in.Text, proposal)})
}

func (b *Brain) knowledgeDraftContext(text string) draftContext {
	input := draftContext{Request: text, Today: dateText(time.Now())}
	terms := draftTermsFor(text)
	for _, acct := range b.Master.Accounts {
		if terms.mentions(acct.Code, acct.Name) && len(input.Accounts) < 25 {
			input.Accounts = append(input.Accounts, CodeName{Code: acct.Code, Name: acct.Name})
		}
	}
	for _, acct := range b.Usage.Accounts {
		if !acct.InChart && acct.Count > 0 && terms.mentions(acct.Code, acct.Name) && len(input.HistoricalAccounts) < 10 {
			input.HistoricalAccounts = append(input.HistoricalAccounts, CodeName{Code: acct.Code, Name: acct.Name})
		}
	}
	for _, parties := range [][]Party{b.Master.Creditors, b.Master.Debtors} {
		for _, party := range parties {
			if terms.mentions(party.Code, party.Name) && len(input.Parties) < 15 {
				input.Parties = append(input.Parties, draftParty{Code: party.Code, Name: party.Name, Kind: party.Kind})
			}
		}
	}
	for _, format := range b.Master.Templates {
		if format.DocCode != "" && terms.mentions(format.DocCode, format.Description) && len(input.Formats) < 15 {
			input.Formats = append(input.Formats, CodeName{Code: format.DocCode, Name: format.Description})
		}
	}
	return input
}

type draftTerms struct {
	normalized string
	codes      []string
}

func draftTermsFor(text string) draftTerms {
	return draftTerms{
		normalized: normalizeName(text),
		codes: strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}),
	}
}

func (t draftTerms) mentionsCode(code string) bool {
	return code != "" && slices.Contains(t.codes, strings.ToLower(code))
}

func (t draftTerms) mentions(code, name string) bool {
	name = normalizeName(name)
	return t.mentionsCode(code) || name != "" && strings.Contains(t.normalized, name)
}

func (b *Brain) explicitRemapOrigin(terms draftTerms, code string) bool {
	if b.explicitDraftAccount(terms, code) {
		return true
	}
	account, found := b.formerAccount(code)
	return found && terms.mentions(account.Code, account.Name)
}

func (b *Brain) explicitDraftAccount(terms draftTerms, code string) bool {
	account, ok := b.chart[code]
	if !ok {
		return false
	}
	if terms.mentionsCode(code) {
		return true
	}
	if !terms.mentions("", account.Name) {
		return false
	}
	name := normalizeName(account.Name)
	for otherCode, other := range b.chart {
		otherName := normalizeName(other.Name)
		if otherCode != code && strings.Contains(otherName, name) && strings.Contains(terms.normalized, otherName) {
			return false
		}
	}
	return true
}

func (b *Brain) explicitDraftParty(terms draftTerms, d KnowledgeData) bool {
	parties := b.Master.Creditors
	if d.PartyKind == "debtor" {
		parties = b.Master.Debtors
	} else if d.PartyKind != "creditor" {
		return false
	}
	for _, party := range parties {
		if party.Code != d.PartyCode {
			continue
		}
		if terms.mentionsCode(party.Code) {
			return true
		}
		if !terms.mentions("", party.Name) {
			return false
		}
		for _, other := range parties {
			if other.Code != party.Code && normalizeName(other.Name) == normalizeName(party.Name) {
				return false
			}
		}
		return true
	}
	return false
}

func (b *Brain) prepareKnowledgeDraft(text string, p draftProposal) knowledgeDraft {
	ask := func(question string) knowledgeDraft { return knowledgeDraft{Question: question} }
	if q := strings.TrimSpace(p.Question); q != "" && utf8.RuneCountInString(q) <= 400 {
		return ask(q)
	}
	d := p.Data
	terms := draftTermsFor(text)
	if p.Kind == "remap" {
		from, to := strings.TrimSpace(p.ReplaceFrom), strings.TrimSpace(p.ReplaceTo)
		d.FromAccount, d.ToAccount = strings.TrimSpace(d.FromAccount), strings.TrimSpace(d.ToAccount)
		if (from != "" && d.FromAccount != "" && from != d.FromAccount) ||
			(to != "" && d.ToAccount != "" && to != d.ToAccount) {
			return ask("กรุณาระบุรหัสบัญชีเดิมและบัญชีใหม่ให้ชัดเจน")
		}
		if ruleSpecificity(d) > 0 {
			p.Kind = "rule"
			p.ReplaceFrom, p.ReplaceTo = firstNonEmpty(d.FromAccount, from), firstNonEmpty(d.ToAccount, to)
		} else {
			if terms.mentions("", "เฉพาะ") {
				return ask("กรุณาระบุเงื่อนไขของบิลที่ต้องการเปลี่ยนบัญชี เช่น รหัสคู่ค้าและคำในรายละเอียดรายการ")
			}
			if (d.FromAccount == "" || d.ToAccount == "") && from != "" && to != "" {
				// A scoped substitution uses the same pair of fields. Require explicit
				// shop-wide intent before using them to complete a broader remap.
				shopWide := terms.mentions("", "ทั้งกิจการ") || terms.mentions("", "ทั้งร้าน") || terms.mentions("", "ไม่จำกัดคู่ค้าหรือประเภทบิล")
				if !shopWide {
					return ask("ต้องการเปลี่ยนบัญชีเฉพาะบิลที่ตรงเงื่อนไข หรือแทนรหัสในคำแนะนำของทั้งกิจการ?")
				}
				d.FromAccount, d.ToAccount = from, to
			}
		}
	}
	var before []KnowledgeLine
	switch p.Kind {
	case "rule":
		switch strings.ToLower(strings.TrimSpace(d.BillType)) {
		case "sale", "sales", "บิลขาย":
			d.BillType = "sale"
		case "purchase", "purchases", "บิลซื้อ":
			d.BillType = "purchase"
		}
		if d.PartyCode != "" && d.PartyKind == "" {
			switch d.BillType {
			case "purchase":
				d.PartyKind = "creditor"
			case "sale":
				d.PartyKind = "debtor"
			}
		}
		if d.PartyCode != "" && !b.explicitDraftParty(terms, d) {
			return ask("บิลนี้เป็นของคู่ค้ารหัสไหนในทะเบียนของกิจการ?")
		}
		if d.PartyTaxID != "" && !terms.mentionsCode(d.PartyTaxID) {
			return ask("ถ้าต้องการเจาะจงด้วยเลขผู้เสียภาษีคู่ค้า กรุณาระบุเลขตามบิล")
		}
		if d.Contains != "" && !terms.mentions("", d.Contains) {
			return ask("ต้องการให้ใช้กับบิลที่มีคำว่าอะไรในรายละเอียดรายการ?")
		}
		if d.DocFormat != "" && !slices.ContainsFunc(b.Master.Templates, func(t Template) bool {
			return t.DocCode == d.DocFormat && terms.mentions(t.DocCode, t.Description)
		}) {
			return ask("ต้องการให้ใช้กับรหัสประเภทเอกสารใดของกิจการ?")
		}
		if len(d.Lines) == 0 && (p.ReplaceFrom != "" || p.ReplaceTo != "") {
			if p.ReplaceFrom == p.ReplaceTo || d.VAT != nil || d.WHT != nil || !b.explicitRemapOrigin(terms, p.ReplaceFrom) || !b.explicitDraftAccount(terms, p.ReplaceTo) {
				return ask("กรุณาระบุรหัสบัญชีเดิมและบัญชีใหม่ให้ชัดเจน หรือระบุเดบิตและเครดิตที่ต้องการ")
			}
			before = b.draftHistoryLines(d, p.ReplaceFrom)
			if before == nil {
				return ask("ประวัติยังไม่พอให้เลือกวิธีลงบัญชีเดียว กรุณาระบุรหัสเดบิตและเครดิตที่ต้องการ รวมถึงภาษีหรือการแบ่งยอดถ้ามี")
			}
			d.Lines = slices.Clone(before)
			for i := range d.Lines {
				if d.Lines[i].AccountCode == p.ReplaceFrom {
					d.Lines[i].AccountCode = p.ReplaceTo
				}
			}
		} else {
			for i := range d.Lines {
				line := &d.Lines[i]
				switch strings.ToLower(strings.TrimSpace(line.Side)) {
				case "debit", "เดบิต":
					line.Side = "D"
				case "credit", "เครดิต":
					line.Side = "C"
				}
				if !b.explicitDraftAccount(terms, line.AccountCode) {
					return ask("กรุณาระบุรหัสบัญชีเดบิตและเครดิตจากผังบัญชีของกิจการ เพื่อให้เลือกได้ตรงรายการ")
				}
			}
		}
	case "remap":
		if !b.explicitRemapOrigin(terms, d.FromAccount) || !b.explicitDraftAccount(terms, d.ToAccount) {
			return ask("กรุณาระบุรหัสบัญชีเดิมและบัญชีใหม่ให้ชัดเจน")
		}
	case "alias":
		if !terms.mentions("", d.Name) {
			return ask("ชื่อกิจการตามที่เห็นบนหัวบิลเขียนว่าอะไร?")
		}
	case "note":
		// Notes are presented for review and remain advisory context.
	default:
		return ask("อยากให้สมองจำเรื่องอะไร และใช้กับบิลหรือรายการแบบไหน?")
	}
	_, formerOrigin := b.formerAccount(strings.TrimSpace(d.FromAccount))
	if err := validateKnowledge(p.Kind, &d, b.chart, formerOrigin); err != nil {
		return ask(err.Error() + " กรุณาเพิ่มข้อมูลในข้อความแล้วสร้างร่างอีกครั้ง")
	}
	for i := range d.Lines {
		if d.Lines[i].Basis == "" {
			d.Lines[i].Basis = "remainder"
		}
		if d.Lines[i].Basis == "remainder" && d.Lines[i].Weight == 0 {
			d.Lines[i].Weight = 1
		}
	}
	debitFirst := func(a, c KnowledgeLine) int { return strings.Compare(c.Side, a.Side) }
	slices.SortStableFunc(d.Lines, debitFirst)
	slices.SortStableFunc(before, debitFirst)
	return knowledgeDraft{Kind: p.Kind, Data: &d, Before: before}
}

// Copy only a simple, consistent debit/credit pair from matching history.
// Entries with taxes or several accounts need explicit instructions.
func (b *Brain) draftHistoryLines(d KnowledgeData, from string) []KnowledgeLine {
	if d.PartyCode == "" || normalizeDescription(d.Contains) == "" {
		return nil
	}
	d.EffectiveDate = ""
	var chosen []lineAmt
	var signature string
	support := 0
	for _, e := range b.entries {
		if e.src == SourceStatement || !matchesRule(d, knowledgeBillForEntry(e)) {
			continue
		}
		if e.shape.VAT != nil || e.shape.WHT != nil || len(e.lines) != 2 ||
			(support > 0 && signature != e.shape.fullKey()) {
			return nil
		}
		chosen, signature = e.lines, e.shape.fullKey()
		support++
	}
	if support < minSupport(LevelParty) {
		return nil
	}
	lines := make([]KnowledgeLine, 0, 2)
	matches := 0
	for _, line := range chosen {
		if line.code == from {
			matches++
		}
		lines = append(lines, KnowledgeLine{AccountCode: line.code, Side: line.side, Basis: "remainder", Weight: 1})
	}
	if matches != 1 {
		return nil
	}
	return lines
}

const knowledgeDraftInstructions = `Extract only explicitly stated values from the request. Omit absent values. Copy exact account codes from known accounts when given. The application validates required fields and asks any follow-up questions. Use the field names from the response schema. Interpret Buddhist years in Gregorian format, and put 1 in weight when full amount is stated. Use kind rule for a matching condition with debit/credit instructions, remap for shop-wide account replacement, alias for the shop's alternate name, and note for a bookkeeping policy. Output one object with top-level kind and data. Always put bookkeeping facts inside data. The only top-level facts other than kind and data are replace_from and replace_to when scoped substitution is explicitly requested. Example structure for a policy: {"kind":"note","data":{"text":"ข้อความนโยบายตามที่ระบุ"}}.`

var googleKey = regexp.MustCompile(`AIza[0-9A-Za-z_\-]{20,}`)

// redactAPIKey hides a Google API key if an error message ever carries one.
func redactAPIKey(s string) string { return googleKey.ReplaceAllString(s, "AIza***") }

var (
	explicitDebitCode  = regexp.MustCompile(`(?i)(?:เดบิต|debit)\s*(?:บัญชี\s*)?[0-9][a-z0-9_.-]*`)
	explicitCreditCode = regexp.MustCompile(`(?i)(?:เครดิต|credit)\s*(?:บัญชี\s*)?[0-9][a-z0-9_.-]*`)
)

func knowledgeDraftSchema(input draftContext) *genai.Schema {
	str := &genai.Schema{Type: genai.TypeString}
	number := &genai.Schema{Type: genai.TypeNumber}
	enum := func(values ...string) *genai.Schema {
		return &genai.Schema{Type: genai.TypeString, Format: "enum", Enum: values}
	}
	object := func(fields map[string]*genai.Schema) *genai.Schema {
		return &genai.Schema{Type: genai.TypeObject, Properties: fields}
	}
	line := object(map[string]*genai.Schema{"accountcode": str, "side": enum("D", "C"), "basis": enum("remainder", "vat", "wht"), "weight": number})
	line.Required = []string{"accountcode", "side"}
	schema := object(map[string]*genai.Schema{
		"kind":         enum(knowledgeDraftKinds...),
		"replace_from": {Type: genai.TypeString, Description: "Only for an explicit request to replace an old account based on past entries. Omit for a rule with debit and credit lines."},
		"replace_to":   {Type: genai.TypeString, Description: "Only for an explicit account substitution based on past entries. Omit for a rule with debit and credit lines."},
		"data": object(map[string]*genai.Schema{
			"name": str, "text": str, "party_taxid": str, "party_code": str, "party_kind": enum("creditor", "debtor"),
			"contains": str, "docformat": str, "bill_type": enum("purchase", "sale"), "effective_date": str,
			"from_account": {Type: genai.TypeString, Description: "Old posting account code for the remap record"},
			"to_account":   {Type: genai.TypeString, Description: "New posting account code for the remap record"},
			"lines":        {Type: genai.TypeArray, Items: line},
			"vat":          object(map[string]*genai.Schema{"vatrate": number}),
			"wht":          object(map[string]*genai.Schema{"taxrate": number}),
		}),
	})
	schema.Required = []string{"data"}
	data := schema.Properties["data"]
	if len(input.Formats) == 0 {
		delete(data.Properties, "docformat")
	}
	if len(input.Parties) == 0 {
		delete(data.Properties, "party_code")
		delete(data.Properties, "party_kind")
	}
	if explicitDebitCode.MatchString(input.Request) && explicitCreditCode.MatchString(input.Request) {
		delete(schema.Properties, "replace_from")
		delete(schema.Properties, "replace_to")
		data.Description = "The request gives explicit debit and credit codes. Use them as journal lines for a rule."
	}
	return schema
}

var knowledgeDraftKinds = []string{"rule", "remap", "alias", "note"}

func GeminiKnowledgeDraft(ctx context.Context, input draftContext) (draftProposal, error) {
	var proposal draftProposal
	if configs.GEMINI_API_KEY == "" {
		return proposal, errors.New("Gemini is not configured")
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return proposal, err
	}
	client, err := genai.NewClient(ctx, option.WithAPIKey(configs.GEMINI_API_KEY), option.WithEndpoint("https://generativelanguage.googleapis.com"))
	if err != nil {
		return proposal, err
	}
	defer client.Close()
	model := client.GenerativeModel(configs.TEMPLATE_ACCOUNTING_MODEL_NAME)
	model.SetTemperature(0)
	model.SetMaxOutputTokens(2048)
	model.ResponseMIMEType = "application/json"
	model.ResponseSchema = knowledgeDraftSchema(input)
	model.SystemInstruction = genai.NewUserContent(genai.Text(knowledgeDraftInstructions))
	response, err := model.GenerateContent(ctx, genai.Text("Bookkeeping request:\n"+input.Request+"\n\nKnown shop data:\n"+string(payload)))
	if err != nil {
		return proposal, err
	}
	if len(response.Candidates) != 1 || response.Candidates[0].Content == nil ||
		response.Candidates[0].FinishReason != genai.FinishReasonStop {
		reason := "no candidate"
		if len(response.Candidates) > 0 {
			reason = fmt.Sprintf("finish reason %v, %d candidates", response.Candidates[0].FinishReason, len(response.Candidates))
		}
		return proposal, fmt.Errorf("Gemini returned an incomplete draft (%s)", reason)
	}
	var output strings.Builder
	for _, part := range response.Candidates[0].Content.Parts {
		if value, ok := part.(genai.Text); ok {
			output.WriteString(string(value))
		}
	}
	if err = json.Unmarshal([]byte(output.String()), &proposal); err != nil {
		return proposal, fmt.Errorf("Gemini draft is not the expected JSON: %w", err)
	}
	if proposal.Kind != "" && !slices.Contains(knowledgeDraftKinds, proposal.Kind) {
		return proposal, errors.New("Gemini draft has an unsupported kind")
	}
	return proposal, nil
}
