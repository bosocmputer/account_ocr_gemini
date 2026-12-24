package booking

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

type billRead struct {
	mixed, unreadable, amountConflict     bool
	pdfPasswordRequired                   bool
	totalReported, whtMultiple            bool
	vatUnclear, withholdingUnclear        bool
	whtBase, vatBase, vatExempt           *int64
	vatRate, whtRate                      printedTaxRate
	netPayable, retention                 *int64
	voucherGrossCalculated                bool
	totalWasNet, vatRateCalculated        bool
	conflicts                             map[string]bool
	adjustment                            AdjustmentEvidence
	payment                               PaymentEvidence
	printedDate                           string
	sellerNameConflict, buyerNameConflict bool
}

func (s *Store) readBill(ctx context.Context, evidence Evidence) (shopbrain.BookingBill, billRead, error) {
	passwordRequired := false
	bill, facts, err := readBillFromEvidencePages(evidence.Source.GroupID, evidence.Schema, len(evidence.Pages), func(index int) (ExtractedPage, error) {
		ref := evidence.Pages[index]
		passwordRequired = passwordRequired || ref.ErrorCode == pdfPasswordRequired
		if ref.ReadID == "" {
			return ExtractedPage{}, nil
		}
		return s.GetPage(ctx, evidence.Source.ShopID, ref.ReadID)
	})
	facts.pdfPasswordRequired = passwordRequired
	return bill, facts, err
}

func readBillFromEvidencePages(groupID, schema string, pageCount int, read func(int) (ExtractedPage, error)) (shopbrain.BookingBill, billRead, error) {
	bill, facts, err := readBillFromPages(groupID, pageCount, read)
	if err == nil && isPaymentVoucher(bill.DocumentType) {
		normalizeVoucherParties(schema, &bill, &facts)
	}
	return bill, facts, err
}

func readBillFromPages(groupID string, pageCount int, read func(int) (ExtractedPage, error)) (shopbrain.BookingBill, billRead, error) {
	values := map[string]string{}
	amounts := map[string]*int64{}
	ambiguousAmounts := map[string]bool{}
	parts := []string{}
	var subtotals []int64
	facts := billRead{unreadable: pageCount == 0, conflicts: map[string]bool{}}
	for index := 0; index < pageCount; index++ {
		page, err := read(index)
		if err != nil {
			return shopbrain.BookingBill{}, billRead{}, err
		}
		if page.Fields == nil {
			facts.unreadable = true
			continue
		}
		facts.adjustment.observe(page.Fields)
		facts.payment.observe(page.Fields)
		facts.vatRate.observe(page.Fields["vat_rate"])
		facts.whtRate.observe(page.Fields["withholding_rate"])
		withholdingBreakdown := page.Fields["withholding_breakdown"].State
		facts.whtMultiple = facts.whtMultiple || withholdingBreakdown == ObservationFound || withholdingBreakdown == ObservationUnclear
		for _, name := range []string{
			"document_number", "document_date", "document_type", "seller_name", "seller_tax_id",
			"buyer_name", "buyer_tax_id", "currency", "payment",
		} {
			field := page.Fields[name]
			if field.State != ObservationFound {
				continue
			}
			value := strings.TrimSpace(field.Text)
			old := values[name]
			if old == "" {
				values[name] = value
				continue
			}
			switch name {
			case "document_number":
				facts.mixed = facts.mixed || documentNumberKey(old) != documentNumberKey(value)
			case "seller_tax_id", "buyer_tax_id":
				facts.mixed = facts.mixed || !samePrintedTaxID(old, value)
			case "seller_name":
				facts.sellerNameConflict = facts.sellerNameConflict || !strings.EqualFold(old, value)
			case "buyer_name":
				facts.buyerNameConflict = facts.buyerNameConflict || !strings.EqualFold(old, value)
			case "document_date":
				facts.mixed = facts.mixed || !samePrintedBillDate(old, value)
			case "document_type":
				previous, current := groupingDocumentRole(old), groupingDocumentRole(value)
				if current != "" {
					if previous == "" {
						values[name] = value
					} else if previous != current {
						facts.mixed = true
					}
				}
			}
		}
		for _, name := range []string{"total", "vat", "withholding", "subtotal", "withholding_base",
			"vat_taxable_base", "vat_exempt_base", "net_payable", "retention"} {
			field := page.Fields[name]
			if field.State == ObservationUnclear {
				ambiguousAmounts[name] = true
			}
			if field.State != ObservationFound {
				continue
			}
			facts.totalReported = facts.totalReported || name == "total"
			n, ok := parseObservedAmount(name, field.Text)
			if ok && name == "subtotal" {
				subtotals = append(subtotals, n)
			}
			if old := amounts[name]; !ok || (old != nil && *old != n) {
				facts.conflicts[name] = true
				ambiguousAmounts[name] = true
			} else {
				amounts[name] = &n
			}
		}
		if items := page.Fields["items"]; items.State == ObservationFound {
			parts = append(parts, items.Text)
		}
	}
	bill := shopbrain.BookingBill{
		GroupID: groupID, Date: billDate(values["document_date"]), DocumentType: values["document_type"],
		Number: values["document_number"], Description: strings.Join(parts, "\n"), Payment: values["payment"],
		SellerName: values["seller_name"], SellerTaxID: thaiDigits(values["seller_tax_id"]),
		BuyerName: values["buyer_name"], BuyerTaxID: thaiDigits(values["buyer_tax_id"]),
		Currency: values["currency"], VATSatang: amounts["vat"], WHTSatang: amounts["withholding"], SubtotalSatang: amounts["subtotal"],
	}
	bill.Description = limitFact(bill.Description, 4000)
	if amount := amounts["total"]; amount != nil {
		bill.TotalSatang = *amount
	}
	facts.whtBase = amounts["withholding_base"]
	facts.vatUnclear, facts.withholdingUnclear = ambiguousAmounts["vat"], ambiguousAmounts["withholding"]
	if facts.whtMultiple {
		facts.whtBase = nil
	}
	facts.vatBase, facts.vatExempt = amounts["vat_taxable_base"], amounts["vat_exempt_base"]
	facts.netPayable, facts.retention = amounts["net_payable"], amounts["retention"]
	facts.payment.Date = bill.Date
	facts.printedDate = values["document_date"]
	reconcileVAT(&bill, &facts, subtotals)
	facts.amountConflict = len(facts.conflicts) > 0
	if isPaymentVoucher(bill.DocumentType) {
		normalizePaymentVoucher(&bill, &facts)
	}
	return bill, facts, nil
}

func isPaymentVoucher(title string) bool {
	switch strings.ToLower(strings.Join(strings.Fields(title), "")) {
	case "ใบสำคัญจ่าย", "paymentvoucher":
		return true
	}
	return false
}

var voucherWithholdingRate = regexp.MustCompile(`(?:ภาษี\s*)?หัก\s*ณ\.?\s*ที่\s*จ่าย\s*([0-9]{1,3}(?:\.[0-9]{1,2})?)\s*%`)

func normalizeVoucherParties(schema string, bill *shopbrain.BookingBill, facts *billRead) {
	version, err := strconv.Atoi(schema)
	if err != nil || version < 8 {
		return // Older readers returned seller/buyer as general invoice roles.
	}
	// Schema 8 established issuer (payer) and recipient (payee) field order.
	bill.SellerName, bill.BuyerName = bill.BuyerName, bill.SellerName
	bill.SellerTaxID, bill.BuyerTaxID = bill.BuyerTaxID, bill.SellerTaxID
	facts.sellerNameConflict, facts.buyerNameConflict = facts.buyerNameConflict, facts.sellerNameConflict
}

func normalizePaymentVoucher(bill *shopbrain.BookingBill, facts *billRead) {
	if facts.mixed || facts.unreadable || facts.amountConflict || facts.vatUnclear || facts.withholdingUnclear ||
		observedSatang(bill.VATSatang) != 0 || observedSatang(facts.retention) != 0 || bill.SubtotalSatang == nil {
		return
	}
	gross, wht := *bill.SubtotalSatang, observedSatang(bill.WHTSatang)
	if gross <= 0 || wht <= 0 || wht >= gross {
		return
	}
	net := gross - wht
	// Older evidence sometimes stored the printed bottom-line (net) as total.
	// Correct it only when it exactly reconciles with the printed subtotal and deduction.
	if facts.netPayable == nil && facts.totalReported && bill.TotalSatang == net {
		facts.netPayable = &net
		bill.TotalSatang, facts.voucherGrossCalculated = gross, true
	} else if facts.netPayable != nil && *facts.netPayable == net && !facts.totalReported {
		bill.TotalSatang, facts.voucherGrossCalculated = gross, true
	} else if bill.TotalSatang != gross || facts.netPayable != nil && *facts.netPayable != net {
		facts.amountConflict = true
		return
	}
	if facts.whtMultiple {
		return
	}
	if facts.whtRate.value == nil && !facts.whtRate.unclear {
		for _, match := range voucherWithholdingRate.FindAllStringSubmatch(thaiDigits(bill.Description), -1) {
			facts.whtRate.observe(Observed{State: ObservationFound, Text: match[1]})
		}
	}
	if rate := facts.whtRate.rate(0); facts.whtBase == nil && rate > 0 && int64(math.Round(float64(gross)*rate/100)) == wht {
		facts.whtBase = &gross
	}
}

var taxPercentage = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,2})?$`)

type printedTaxRate struct {
	value   *float64
	unclear bool
}

func (r *printedTaxRate) observe(field Observed) {
	if field.State == ObservationUnclear {
		r.unclear = true
	}
	if field.State != ObservationFound {
		return
	}
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(thaiDigits(field.Text)), "%"))
	value, err := strconv.ParseFloat(text, 64)
	if !taxPercentage.MatchString(text) || err != nil || value > 100 || (r.value != nil && *r.value != value) {
		r.unclear = true
		return
	}
	r.value = &value
}

func (r printedTaxRate) rate(history float64) float64 {
	if r.unclear {
		return 0
	}
	if r.value != nil {
		if history > 0 && math.Abs(history-*r.value) > 0.000001 {
			return 0
		}
		return *r.value
	}
	return history
}

func groupingDocumentRole(title string) string {
	if action := relatedAction(title); action != "" {
		return action
	}
	if isPaymentVoucher(title) {
		return "payment_voucher"
	}
	name := strings.ToLower(title)
	if strings.Contains(name, "ใบกำกับภาษี") || strings.Contains(name, "ใบแจ้งหนี้") ||
		strings.Contains(name, "ใบเสร็จรับเงิน") || strings.Contains(name, "invoice") ||
		strings.Contains(name, "receipt") {
		return "invoice_or_receipt"
	}
	return ""
}

func thaiDigits(value string) string {
	return strings.Map(func(c rune) rune {
		if c >= '๐' && c <= '๙' {
			return '0' + c - '๐'
		}
		return c
	}, value)
}

var printedTaxDigits = regexp.MustCompile(`^[0-9]{13}$`)
var printedTaxSeparators = strings.NewReplacer("-", "", " ", "")

func samePrintedTaxID(left, right string) bool {
	if strings.EqualFold(strings.TrimSpace(left), strings.TrimSpace(right)) {
		return true
	}
	a := printedTaxSeparators.Replace(thaiDigits(left))
	b := printedTaxSeparators.Replace(thaiDigits(right))
	return a == b && printedTaxDigits.MatchString(a) && a != "0000000000000"
}

// checkedTaxID returns a printed Thai tax ID only when its check digit agrees,
// so a misread digit never reaches a tax report.
func checkedTaxID(value string) string {
	id := printedTaxSeparators.Replace(thaiDigits(strings.TrimSpace(value)))
	if !printedTaxDigits.MatchString(id) || id == "0000000000000" {
		return ""
	}
	sum := 0
	for i := range 12 {
		sum += int(id[i]-'0') * (13 - i)
	}
	if (11-sum%11)%10 != int(id[12]-'0') {
		return ""
	}
	return id
}

func limitFact(value string, maxChars int) string {
	for i := range value {
		if maxChars == 0 {
			return value[:i]
		}
		maxChars--
	}
	return value
}

var printedMoney = regexp.MustCompile(`^(-?)([0-9]+|[0-9]{1,3}(,[0-9]{3})+)(\.([0-9]{1,2}))?$`)

func parseObservedAmount(name, value string) (int64, bool) {
	value = strings.ReplaceAll(value, "−", "-")
	deduction := name == "withholding" || name == "retention"
	if deduction {
		value = stripBahtNotation(value)
		if strings.HasPrefix(value, "(") && strings.HasSuffix(value, ")") {
			value = value[1 : len(value)-1]
		}
	}
	amount, ok := parseSatang(value)
	if deduction && amount < 0 {
		amount = -amount
	}
	return amount, ok
}

func parseSatang(value string) (int64, bool) {
	value = stripBahtNotation(thaiDigits(value))
	parts := printedMoney.FindStringSubmatch(value)
	if parts == nil {
		return 0, false
	}
	baht, err := strconv.ParseInt(strings.ReplaceAll(parts[2], ",", ""), 10, 64)
	if err != nil || baht > 99_999_999_999 {
		return 0, false
	}
	fraction := parts[5]
	if len(fraction) == 1 {
		fraction += "0"
	}
	cents, _ := strconv.ParseInt(fraction, 10, 64)
	result := baht*100 + cents
	if parts[1] == "-" {
		result = -result
	}
	return result, true
}

func stripBahtNotation(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	if after, ok := strings.CutPrefix(value, "THB"); ok {
		value = after
	} else {
		value = strings.TrimPrefix(value, "฿")
	}
	value = strings.TrimSpace(value)
	if before, ok := strings.CutSuffix(value, "THB"); ok {
		value = before
	} else {
		value = strings.TrimSuffix(value, "บาท")
	}
	return strings.TrimSpace(value)
}

var thaiMonthName = []string{"มกราคม", "กุมภาพันธ์", "มีนาคม", "เมษายน", "พฤษภาคม", "มิถุนายน", "กรกฎาคม", "สิงหาคม", "กันยายน", "ตุลาคม", "พฤศจิกายน", "ธันวาคม"}
var thaiMonthShort = []string{"มค", "กพ", "มีค", "เมย", "พค", "มิย", "กค", "สค", "กย", "ตค", "พย", "ธค"}
var printedBuddhistMarker = regexp.MustCompile(`พ\.\s*ศ\.?`)
var printedGregorianMarker = regexp.MustCompile(`ค\.\s*ศ\.?`)
var numericBillDate = regexp.MustCompile(`^(?:[0-9]{4}[-/.][0-9]{1,2}[-/.][0-9]{1,2}|[0-9]{1,2}[-/.][0-9]{1,2}[-/.][0-9]{4})$`)

func samePrintedBillDate(left, right string) bool {
	if date := billDate(left); date != "" {
		return date == billDate(right)
	}
	return strings.Join(strings.Fields(thaiDigits(left)), " ") == strings.Join(strings.Fields(thaiDigits(right)), " ")
}

func billDate(raw string) string {
	raw = strings.TrimSpace(thaiDigits(raw))
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "วันที่"))
	buddhist, gregorian := printedBuddhistMarker.MatchString(raw), printedGregorianMarker.MatchString(raw)
	if buddhist && gregorian {
		return ""
	}
	raw = printedBuddhistMarker.ReplaceAllString(raw, " ")
	raw = printedGregorianMarker.ReplaceAllString(raw, " ")
	raw = strings.ReplaceAll(raw, " เดือน ", " ")
	numeric := strings.Join(strings.Fields(raw), "")
	var dd, mm, yyyy string
	if numericBillDate.MatchString(numeric) {
		numbers := strings.FieldsFunc(numeric, func(c rune) bool { return c == '-' || c == '/' || c == '.' })
		if len(numbers[0]) == 4 {
			yyyy, mm, dd = numbers[0], numbers[1], numbers[2]
		} else {
			dd, mm, yyyy = numbers[0], numbers[1], numbers[2]
		}
	} else {
		text := strings.Fields(raw)
		if len(text) != 3 || len(text[2]) != 4 {
			return ""
		}
		dd, yyyy = text[0], text[2]
		monthName := strings.ReplaceAll(text[1], ".", "")
		for i, name := range thaiMonthName {
			english := time.Month(i + 1).String()
			if text[1] == name || monthName == thaiMonthShort[i] ||
				strings.EqualFold(monthName, english) || strings.EqualFold(monthName, english[:3]) {
				mm = strconv.Itoa(i + 1)
				break
			}
		}
	}
	year, yerr := strconv.Atoi(yyyy)
	month, merr := strconv.Atoi(mm)
	day, derr := strconv.Atoi(dd)
	if yerr != nil || merr != nil || derr != nil {
		return ""
	}
	if gregorian && year >= 2400 {
		return ""
	}
	if buddhist || year >= 2400 {
		year -= 543
	}
	if year < 1900 || year > 2199 {
		return ""
	}
	date, err := time.Parse("2006-01-02", fmt.Sprintf("%04d-%02d-%02d", year, month, day))
	if err != nil {
		return ""
	}
	return date.Format("2006-01-02")
}
