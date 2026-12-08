package shopbrain

import (
	"strings"
	"testing"
)

func TestKnowledgeDraftCanReplaceAFormerAccountFromThisShopsHistory(t *testing.T) {
	b := &Brain{
		chart: map[string]Account{"510": {Code: "510", Name: "ค่าขนส่ง"}},
		Usage: Usage{Accounts: []AccountUsage{{Code: "499", Name: "รหัสเก่าค่าขนส่ง", Count: 1}}},
	}
	const text = "ตั้งแต่ 2026-11-25 ใช้บัญชี 510 แทน 499 ทั้งกิจการ"
	ctx := b.knowledgeDraftContext(text)
	if len(ctx.HistoricalAccounts) != 1 || ctx.HistoricalAccounts[0].Code != "499" {
		t.Fatalf("the model should receive the named former account: %+v", ctx)
	}
	proposal := draftProposal{Kind: "remap", Data: KnowledgeData{FromAccount: "499", ToAccount: "510", EffectiveDate: "2026-11-25"}}
	if draft := b.prepareKnowledgeDraft(text, proposal); draft.Data == nil || draft.Data.FromAccount != "499" {
		t.Fatalf("expected a verified remap from this shop's history: %+v", draft)
	}
	proposal.Data.ToAccount, proposal.Data.FromAccount = "499", "510"
	if draft := b.prepareKnowledgeDraft(text, proposal); draft.Data != nil || draft.Question == "" {
		t.Fatalf("former account accepted as a new posting account: %+v", draft)
	}
}

func TestKnowledgeDraftValidatesRemapReturnedInReplacementFields(t *testing.T) {
	b := &Brain{chart: map[string]Account{
		"41101": {Code: "41101"},
		"41102": {Code: "41102"},
		"41999": {Code: "41999"},
	}}
	const text = "ตั้งแต่วันที่ 3 ธันวาคม 2569 ถ้าคำแนะนำลงบัญชีใช้บัญชี 41101 ให้ใช้บัญชี 41102 แทน โดยไม่จำกัดคู่ค้าหรือประเภทบิล"
	proposal := draftProposal{Kind: "remap", ReplaceFrom: "41101", ReplaceTo: "41102", Data: KnowledgeData{EffectiveDate: "2026-12-03"}}
	if draft := b.prepareKnowledgeDraft(text, proposal); draft.Data == nil || draft.Data.FromAccount != "41101" || draft.Data.ToAccount != "41102" {
		t.Fatalf("expected the explicit shop-wide replacement to be recognized: %+v", draft)
	}
	if draft := b.prepareKnowledgeDraft("เฉพาะบิลค่าขนส่ง ใช้ 41102 แทน 41101 ตั้งแต่ 3 ธันวาคม 2569", proposal); draft.Data != nil || draft.Question == "" {
		t.Fatalf("a scoped request must not become a shop-wide remap: %+v", draft)
	}
	missingScope := proposal
	missingScope.Data.FromAccount, missingScope.Data.ToAccount = "41101", "41102"
	if draft := b.prepareKnowledgeDraft("เฉพาะบิลค่าขนส่ง ใช้ 41102 แทน 41101 ตั้งแต่ 3 ธันวาคม 2569", missingScope); draft.Data != nil || draft.Question == "" {
		t.Fatalf("a complete account pair must not bypass a missing bill restriction: %+v", draft)
	}
	for _, change := range []func(*draftProposal){
		func(p *draftProposal) { p.Data.ToAccount = "41101" },
		func(p *draftProposal) { p.ReplaceTo = "41999" },
		func(p *draftProposal) { p.Data.Contains = "รายได้" },
		func(p *draftProposal) { p.Data.EffectiveDate = "" },
	} {
		invalid := proposal
		change(&invalid)
		if draft := b.prepareKnowledgeDraft(text, invalid); draft.Data != nil || draft.Question == "" {
			t.Fatalf("conflicting, invented, scoped or undated remap accepted: %+v", draft)
		}
	}
}

func TestKnowledgeDraftValidation(t *testing.T) {
	b := &Brain{chart: map[string]Account{
		"510": {Code: "510", Name: "ค่าขนส่ง"},
		"520": {Code: "520", Name: "ค่าใช้จ่ายเบ็ดเตล็ด"},
		"210": {Code: "210", Name: "เจ้าหนี้การค้า"},
	}, Master: MasterData{Creditors: []Party{{Kind: "creditor", Code: "C1", Name: "บริษัท เอบัญชี จำกัด"}}}}
	valid := func() draftProposal {
		return draftProposal{Kind: "rule", Data: KnowledgeData{PartyKind: "creditor", PartyCode: "C1", BillType: "purchase", Contains: "ค่าขนส่ง", EffectiveDate: "2026-12-01", Lines: []KnowledgeLine{{AccountCode: "510", Side: "D"}, {AccountCode: "210", Side: "C"}}}}
	}
	text := "ตั้งแต่ 1 ธ.ค. 2569 บิลซื้อจากบริษัท เอบัญชี จำกัด ที่มีคำว่า ค่าขนส่ง เดบิต 510 เครดิต 210"
	p := valid()
	result := b.prepareKnowledgeDraft(text, p)
	if result.Kind != "rule" || result.Question != "" || len(result.Data.Lines) != 2 {
		t.Fatalf("expected validated rule: %+v", result)
	}
	p.ReplaceFrom, p.ReplaceTo = "unrequested", "unrequested"
	result = b.prepareKnowledgeDraft(text, p)
	if result.Kind != "rule" || result.Question != "" || len(result.Data.Lines) != 2 || len(result.Before) != 0 {
		t.Fatalf("explicit journal lines should use the direct rule path: %+v", result)
	}
	p.Data.Lines[0].AccountCode = "520"
	if result := b.prepareKnowledgeDraft(text, p); result.Kind != "" || result.Question == "" {
		t.Fatalf("accepted code absent from the user's text: %+v", result)
	}
	p = valid()
	p.Data.PartyCode = "C9"
	if result := b.prepareKnowledgeDraft(text, p); result.Kind != "" || result.Question == "" {
		t.Fatalf("accepted unknown party: %+v", result)
	}
	p = valid()
	p.Data.EffectiveDate = ""
	if result := b.prepareKnowledgeDraft(text, p); result.Kind != "" || !strings.Contains(result.Question, "วันที่") {
		t.Fatalf("expected effective date clarification: %+v", result)
	}
}

func TestKnowledgeDraftSchemaKeepsAccountReplacementForRequestsWithoutBothSides(t *testing.T) {
	direct := knowledgeDraftSchema(draftContext{Request: "เดบิตบัญชี 11111 เต็มยอด เครดิตบัญชี 41102 เต็มยอด"})
	if len(direct.Required) != 1 || direct.Required[0] != "data" || direct.Properties["question"] != nil {
		t.Fatal("Gemini should always return the data object for server-side validation")
	}
	if direct.Properties["replace_from"] != nil || direct.Properties["replace_to"] != nil || direct.Properties["data"].Properties["lines"] == nil {
		t.Fatal("direct rules should describe journal lines without a history replacement")
	}
	if direct.Properties["data"].Properties["party_code"] != nil || direct.Properties["data"].Properties["docformat"] != nil {
		t.Fatal("conditions without named candidates should be omitted")
	}
	replace := knowledgeDraftSchema(draftContext{Request: "สำหรับบิลค่าขนส่ง ใช้บัญชี 510 แทน 520"})
	if replace.Properties["replace_from"] == nil || replace.Properties["replace_to"] == nil {
		t.Fatal("scoped account replacement should still be available")
	}
}

func TestKnowledgeDraftValidatesExtractedRuleWithoutRepeatingProvidedFacts(t *testing.T) {
	b := &Brain{chart: map[string]Account{
		"11111": {Code: "11111", Name: "เงินสดในมือ"},
		"41102": {Code: "41102", Name: "รายได้ยกเว้น VAT"},
	}}
	text := "บิลขายที่มีคำว่า SBQA-DRAFT-ONLY เดบิตบัญชี 11111 เครดิตบัญชี 41102 เริ่มวันที่ 3 ธันวาคม 2569"
	p := draftProposal{Kind: "rule", Data: KnowledgeData{
		Contains: "SBQA-DRAFT-ONLY", BillType: "sales", EffectiveDate: "2026-12-03",
		Lines: []KnowledgeLine{{AccountCode: "11111", Side: "debit"}, {AccountCode: "41102", Side: "credit"}},
	}}
	result := b.prepareKnowledgeDraft(text, p)
	if result.Data == nil || result.Data.BillType != "sale" || result.Data.Lines[0].Side != "D" || result.Data.Lines[1].Side != "C" {
		t.Fatalf("explicit request should return a sale rule after normalizing extracted values: %+v", result)
	}
	p.Data.Lines = p.Data.Lines[:1]
	if result := b.prepareKnowledgeDraft(text, p); result.Data != nil || !strings.Contains(result.Question, "เดบิตและเครดิต") {
		t.Fatalf("missing credit must still require clarification: %+v", result)
	}
}

func TestKnowledgeDraftReusesOnlyUnambiguousHistory(t *testing.T) {
	m := MasterData{
		Accounts:  []Account{{Code: "510", Name: "ค่าขนส่ง"}, {Code: "520", Name: "ค่าใช้จ่ายเบ็ดเตล็ด"}, {Code: "210", Name: "เจ้าหนี้การค้า"}, {Code: "110", Name: "เงินสด"}},
		Creditors: []Party{{Kind: "creditor", Code: "C1", Name: "บริษัท เอบัญชี จำกัด"}},
	}
	first := purchase("draft-1", 1, creditor("C1", ""), "520", 100)
	first.AccountDescription = "ค่าขนส่งสินค้า"
	first.Vats = nil
	first.Details = []rawDetail{{AccountCode: "520", Debit: 100}, {AccountCode: "210", Credit: 100}}
	second := first
	second.GuidFixed, second.DocNo, second.DocDate = "draft-2", "PV-draft-2", day(2)
	b := Build(m, []Journal{first, second}, nil, 0, mechanicsOptions(day(10)))
	text := "ตั้งแต่ 1 ธ.ค. 2569 บิลซื้อค่าขนส่งของบริษัท เอบัญชี จำกัด ใช้ค่าขนส่งแทนค่าใช้จ่ายเบ็ดเตล็ด"
	p := draftProposal{Kind: "rule", ReplaceFrom: "520", ReplaceTo: "510", Data: KnowledgeData{PartyKind: "creditor", PartyCode: "C1", BillType: "purchase", Contains: "ค่าขนส่ง", EffectiveDate: "2026-12-01"}}
	result := b.prepareKnowledgeDraft(text, p)
	if result.Kind != "rule" || len(result.Before) != 2 || result.Data.Lines[0].AccountCode != "510" || result.Data.Lines[1].AccountCode != "210" {
		t.Fatalf("expected to reuse the matching shape: %+v", result)
	}
	scoped := draftProposal{Kind: "remap", Data: KnowledgeData{
		FromAccount: "520", ToAccount: "510", PartyCode: "C1", BillType: "purchase", Contains: "ค่าขนส่ง", EffectiveDate: "2026-12-01",
	}}
	result = b.prepareKnowledgeDraft(text, scoped)
	if result.Kind != "rule" || len(result.Before) != 2 || result.Data.PartyKind != "creditor" || result.Data.PartyCode != "C1" ||
		result.Data.Contains != "ค่าขนส่ง" || result.Data.Lines[0].AccountCode != "510" || result.Data.Lines[1].AccountCode != "210" {
		t.Fatalf("a replacement with verified bill restrictions should reuse the matching history as a rule: %+v", result)
	}
	pairOnly := scoped
	pairOnly.Data.PartyCode = ""
	if result := b.prepareKnowledgeDraft("เฉพาะบิลซื้อที่มีคำว่า ค่าขนส่ง ใช้ 510 แทน 520 ตั้งแต่ 1 ธ.ค. 2569", pairOnly); result.Data != nil || !strings.Contains(result.Question, "เดบิตและเครดิต") {
		t.Fatalf("replacement without sufficiently scoped history should ask for journal accounts: %+v", result)
	}
	second.Details = []rawDetail{{AccountCode: "520", Debit: 100}, {AccountCode: "110", Credit: 100}}
	b = Build(m, []Journal{first, second}, nil, 0, mechanicsOptions(day(10)))
	if result := b.prepareKnowledgeDraft(text, p); result.Kind != "" || result.Question == "" {
		t.Fatalf("accepted ambiguous history: %+v", result)
	}
	if result := b.prepareKnowledgeDraft(text, scoped); result.Data != nil || !strings.Contains(result.Question, "เดบิตและเครดิต") {
		t.Fatalf("scoped remap bypassed conflicting history: %+v", result)
	}
}

func TestDraftErrorLogHidesGoogleKey(t *testing.T) {
	got := redactAPIKey("googleapi: Error 400: API key not valid: AIzaSyA1b2C3d4E5f6G7h8I9j0KlMnOpQrStUvW")
	if strings.Contains(got, "SyA1b2") || !strings.Contains(got, "AIza***") {
		t.Errorf("key not hidden: %s", got)
	}
}
