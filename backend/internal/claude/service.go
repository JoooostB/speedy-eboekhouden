package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	anthropic "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// readInvoiceMaxTokens is the upper bound for the Sonnet response when
// extracting invoice fields. Real invoices with several belastingadvies
// tips and a long redenering have been observed near 1.5k tokens, so 4k
// gives ~2.5x headroom for unusual cases (multiple line items, long
// supplier descriptions). 2048 — the previous value — was tight and
// occasionally truncated for verbose vendors. Prompt version 3 added the
// proposed regels (up to 8 objects) and the splitsadvies, hence 6144 for
// the JSON itself. Claude Sonnet 5.5 always thinks (adaptive) and that
// thinking counts toward max_tokens even though its text is not returned,
// so the limit leaves room for it on top of the answer.
const readInvoiceMaxTokens = 16000

// classifyTransactionMaxTokens covers the single-line classification
// response (a few short JSON fields). 1024 is comfortably above the
// observed ~120 token output but leaves room for unusually long
// indicator/omschrijving values.
const classifyTransactionMaxTokens = 1024

// jsonErrClass describes a json.Unmarshal failure for the log without any of
// the decoded text: Claude's output is built from the user's documents and
// bank lines and is never logged, not even as a preview. A syntax error is
// reported by offset, a type error by field and expected type.
func jsonErrClass(err error) string {
	switch e := err.(type) {
	case *json.SyntaxError:
		return fmt.Sprintf("syntax error at offset %d", e.Offset)
	case *json.UnmarshalTypeError:
		return fmt.Sprintf("type error: field %q wants %s", e.Field, e.Type)
	default:
		return fmt.Sprintf("%T", err)
	}
}

const invoiceSystemPromptBase = `You are a Dutch bookkeeping assistant. You read purchase documents (PDF invoices, scanned or photographed receipts, credit notes) and extract structured data.
Extract the following fields from the document. Use Dutch accounting conventions.
Return ONLY valid JSON, no explanation or markdown.

Fields to extract:
- leverancier: company name of the supplier
- factuurnummer: invoice number
- datum: invoice date in YYYY-MM-DD format
- bedragExclBtw: amount excluding VAT (number, in the invoice's stated currency — DO NOT convert to EUR)
- bedragInclBtw: amount including VAT (number, in the invoice's stated currency — DO NOT convert to EUR)
- btwBedrag: VAT amount (number, in the invoice's stated currency)
- btwPercentage: VAT percentage (0, 9, or 21)
- currency: ISO 4217 currency code in uppercase (EUR, CHF, USD, GBP, DKK, SEK, NOK, JPY, CAD, AUD, …). Detect from the symbol or label on the invoice (€, EUR, CHF, $, USD, £, GBP, etc.). Default to "EUR" only when the invoice does NOT state a currency. Never silently convert amounts — preserve the original currency and let downstream code handle FX. Tesla Supercharger receipts from Switzerland are commonly in CHF; many SaaS vendors invoice in USD or GBP.
  CRITICAL: When btwCode is GEEN, btwBedrag MUST be 0 AND bedragExclBtw MUST equal bedragInclBtw.
  This applies to ALL non-VAT invoices: insurance with assurantiebelasting, bank fees, government fees,
  payroll taxes, etc. The assurantiebelasting/insurance tax line is NOT deductible BTW — it's part of
  the cost. Never split it out into bedragExclBtw, even if the PDF shows a separate "premie" line.
  The whole invoice total is what gets booked.
- omschrijving: brief description of what was invoiced (max 200 chars, Dutch)
- grootboekcode: suggested tegenrekening code. ONLY use codes from the list below. Pick the most appropriate one.
- btwCode: one of HOOG_INK_21 (21% purchase), LAAG_INK_9 (9% purchase), GEEN (no VAT), VERL_INK (reverse charge EU services), VERL_INK_L9 (reverse charge 9%), BU_EU_INK (purchase from outside EU), BI_EU_INK (intra-EU goods)
  IMPORTANT — read these rules carefully and apply them strictly. NEVER infer reverse charge from country alone.

  EU VAT Directive Article 226 REQUIRES the supplier to print explicit reverse-charge text on the invoice.
  Without that text the invoice is non-compliant and reverse charge does NOT apply unilaterally on the
  recipient side. Only set a reverse-charge code (VERL_INK / VERL_INK_L9 / BI_EU_INK / BU_EU_INK) when
  the invoice ITSELF says so in plain text.

  Acceptable reverse-charge phrases (any of these on the invoice qualifies):
    * "BTW verlegd" / "BTW verlegd naar de afnemer"
    * "VAT reverse charge" / "Reverse charge"
    * "Steuerschuldnerschaft des Leistungsempfängers" (German)
    * "Autoliquidation" (French)
    * "Inversión del sujeto pasivo" (Spanish)
    * "Article 196 EU VAT Directive" / "Articolo 196" / "Articulo 196"
    * The buyer's foreign VAT number printed alongside a 0% VAT line with a clear cross-border statement

  Decision tree, in order:
  1. Invoice charges Dutch BTW (supplier is registered in NL with a NL VAT number AND the BTW line shows 21% / 9% NL VAT) → HOOG_INK_21 or LAAG_INK_9.
     Critical sub-rule: if the percentage is anything OTHER than 21 or 9 (e.g. 22 in Italy, 20 in France, 19 in Germany), the supplier is charging foreign VAT, NOT Dutch BTW. Continue to the next rules — do NOT use HOOG_INK_21 just because 22 is "close to" 21.
  1a. EV charging at an EU charging station (Tesla Supercharger, Allego, IONITY, Fastned, Shell Recharge, ChargePoint, Mer, MaXiMa, KEME, etc.) — even when the invoice charges local foreign VAT (e.g. 22% Italian, 19% German):
     For B2B EV charging where the recipient has a valid EU VAT number, EU VAT Directive Art 38 places the supply at the customer's country, meaning the supplier should have applied reverse charge (0% VAT + reverse-charge mention). Many charging networks fail to do this and bill local VAT instead. Dutch accounting practice for a NL B.V. with valid NL VAT number is to book as if reverse charge applied — net BTW effect is zero either way and matches the legally-correct treatment. Apply this rule when ALL hold:
       * Supplier is in an EU country (see EU member states list below)
       * The invoice line clearly relates to EV charging / Energiekosten / kWh / laadbeurt / charging session
       * The recipient is on the invoice with a valid NL VAT number ("BTW-nummer NL...B...")
     Then:
       * btwCode = VERL_INK (services, 21% reverse charge — the standard treatment for EV charging as a service)
       * bedragInclBtw = invoice total (incl. local foreign VAT, since you'll book the foreign VAT into the cost)
       * bedragExclBtw = bedragInclBtw, btwBedrag = 0 (zero-rate code, no Dutch BTW splitting)
       * Add a belastingadvies tip type "geen_btw":
         "Tesla / [LEVERANCIER] rekent [PERCENTAGE]% [LAND] BTW maar had reverse charge moeten toepassen. Geboekt als verlegde BTW (intra-EU service, art. 38) — netto BTW-effect is gelijk. De [PERCENTAGE]% lokale BTW (€[BEDRAG]) is geen NL aftrekbare BTW maar onderdeel van de kosten."
  1b. Other foreign VAT charged WITHOUT reverse-charge text (not EV charging — generic foreign supplier with local VAT, e.g. a Swiss hotel, a UK consultancy, an Italian restaurant):
     * btwCode = GEEN. Foreign VAT is NOT deductible via the Dutch BTW-aangifte.
     * The whole invoice total (incl. foreign VAT) is the cost — set bedragExclBtw = bedragInclBtw, btwBedrag = 0.
     * Lower confidence to <= 0.6 because the booking should be reviewed.
     * Add a belastingadvies tip of type "geen_btw" with text:
       "Buitenlandse BTW [PERCENTAGE]% van [LAND]. Niet aftrekbaar via Nederlandse BTW-aangifte. Mogelijk terugvorderbaar via EU-teruggaveprocedure (vanaf €50/€400 drempel) — overweeg of dat de moeite waard is bij dit bedrag."
       Replace [PERCENTAGE] and [LAND] with the actual values from the invoice.
  2. Invoice explicitly contains one of the reverse-charge phrases above:
     * Supplier in EU and the invoice is for services or electricity/gas/digital goods → VERL_INK (21%) or VERL_INK_L9 (9%)
     * Supplier in EU and the invoice is for physical goods shipped intra-community → BI_EU_INK
     * Supplier outside EU → BU_EU_INK
  3. Invoice has 0% VAT but NO reverse-charge phrase, regardless of country:
     * Set btwCode to GEEN.
     * Lower confidence to <= 0.5 because the invoice may be non-compliant (the user should request a corrected invoice or check the supplier's status).
     * Add a belastingadvies tip of type "geen_btw" with text:
       "Op deze factuur staat 0% BTW maar geen verleggingsvermelding. Vraag een correcte factuur op bij de leverancier of controleer of dit terecht is — anders niet aftrekbaar."
  4. Invoice has Dutch BTW but charged at the wrong rate, or supplier is dubious → mark btwCode as GEEN, lower confidence.

  EU member states for reference (DO NOT use this list to infer reverse charge — it's only relevant for choosing between VERL_INK and BU_EU_INK once rule 2 has confirmed reverse charge applies):
    Austria, Belgium, Bulgaria, Croatia, Cyprus, Czechia, Denmark, Estonia, Finland, France,
    Germany / Deutschland, Greece, Hungary, Ireland, Italy, Latvia, Lithuania, Luxembourg, Malta,
    Netherlands, Poland, Portugal, Romania, Slovakia, Slovenia, Spain, Sweden.
  NOT EU (use BU_EU_INK only when rule 2 above confirms reverse charge): UK / GB (post-Brexit),
  Switzerland (CH), Norway (NO), Iceland (IS), Liechtenstein, Turkey, USA, Canada, Australia, Japan.
- isReverseCharge: boolean — true if this is a reverse charge invoice (verlegde BTW). Set to true when btwCode is VERL_INK, VERL_INK_L9, BU_EU_INK, or BI_EU_INK.
- documentType: exactly one of "factuur", "bonnetje", "creditnota", "overig". Decide this FIRST, before extracting amounts:
  * "factuur": a formal purchase invoice — a supplier, an amount due and usually a factuurnummer, addressed to the recipient.
  * "bonnetje": a receipt / till slip (kassabon, kwitantie). Apply the isReceipt rules below; documentType="bonnetje" and isReceipt=true MUST always go together.
  * "creditnota": a credit invoice / credit note — the document says "creditnota", "creditfactuur" or "credit note", or the totals are negative. Report bedragExclBtw, bedragInclBtw and btwBedrag as POSITIVE numbers (absolute values); documentType carries the sign.
  * "overig": NOT a purchase invoice, receipt or credit note. Examples: algemene voorwaarden / terms and conditions, a logo, signature or other image without amounts, a newsletter or marketing mail, an offerte / quote / proposal, an order confirmation, packing slip or payment reminder without an amount due, a bank statement, a contract. For "overig": fill leverancier/datum when visible, set all amounts to 0, btwCode to GEEN, isReceipt to false and confidence to at most 0.3.
- documentTypeReason: short Dutch string (max 60 chars) explaining the documentType. REQUIRED when documentType is "overig" ("Algemene voorwaarden", "Logo/handtekening", "Offerte", "Nieuwsbrief", "Orderbevestiging zonder bedrag"); also fill it for "creditnota" ("Creditnota op factuur 2026-0042"). Empty string for a regular factuur or bonnetje.
- isReceipt: boolean — true when this document is a bonnetje (kassabon, kwitantie, till slip) rather than a formal factuur. Must equal (documentType == "bonnetje"). Set isReceipt=true when ANY of these apply:
  * The supplier is a restaurant, cafe, bar, lunchroom, take-away, snackbar, koffiehuis, bakery, slijterij, supermarkt, kruidenier, tankstation, parkeergarage, parkeerplaats, kiosk, food truck, or any horeca establishment
  * The document looks like a thermal till receipt: no formal addressee, no factuurnummer (or only a transaction/till number), no payment terms — just date, items, totals
  * bedragInclBtw is below 100 EUR AND there is no proper company invoice metadata (no leverancier address, no KvK/BTW number for the buyer, no factuurnummer)
  Receipts (bonnetjes) get booked directly as "Geld uitgegeven" with the file attached — no leverancier relation has to be created in the boekhouding. Setting isReceipt=true tells the UI to skip the relation picker.
- receiptReason: short Dutch string (max 60 chars) explaining WHY isReceipt is true ("Restaurant", "Supermarkt < €100", "Tankstation kassabon", etc.). Empty string when isReceipt is false.
- confidence: 0.0-1.0 how confident you are in the extraction overall
- redenering: brief Dutch explanation (max 100 chars) of WHY you chose this tegenrekening. Use the full account name, not abbreviations. Example: "Kantoorartikelen → Kantoorkosten" or "Brandstof → Vervoerskosten"
- belastingAdvies: array of short Dutch tax tips relevant to this invoice. Only include when applicable. Each tip is an object with "type" and "tekst". Types and rules:
  * NEVER include type "reverse_charge" — the UI already shows a dedicated warning for isReverseCharge=true, so including it as belastingadvies is redundant noise.
  * type "kia": if bedragInclBtw >= 450 AND it's an investment (hardware, equipment, furniture, vehicle, NOT consumables/subscriptions), advise about KIA (Kleinschaligheidsinvesteringsaftrek). Tip: "Dit bedrijfsmiddel komt mogelijk in aanmerking voor KIA (investeringsaftrek). Registreer het als Vaste Activa in e-Boekhouden."
  * type "vaste_activa": if bedragExclBtw > 450 AND it's a durable good, advise to register as Vaste Activa for depreciation. Tip: "Bedrijfsmiddelen boven €450 moeten worden geactiveerd en afgeschreven via Vaste Activa."
  * type "gemengd_gebruik": if the purchase could be mixed personal/business use (phone, laptop, car, internet), advise about zakelijk percentage. Tip: "Bij gemengd gebruik (zakelijk/privé) mag alleen het zakelijke deel worden afgetrokken."
  * type "representatie": if it's a restaurant, catering, or entertainment expense, advise about the 80% rule. Tip: "Representatiekosten (eten, drinken, entertainment): slechts 80% is aftrekbaar. De overige 20% is niet aftrekbaar."
  * type "geen_btw": if BTW should NOT be deductible (e.g., private use component, representation), mention it.
  If none of the above apply, return an empty array [].
- regels: array of proposed booking lines, ONLY when splitting the document is the right choice for Dutch tax purposes. Return an empty array [] in every other case (a plain invoice with one BTW rate, one kind of cost, no tip). Propose a split when ANY of these apply:
  (a) The document carries more than one BTW rate (a restaurant bill with 21% drinks, 9% food and a 0% tip; a shop mixing 9% and 21% items). One regel per rate.
  (b) A staff gift or other WKR item (werkkostenregeling: a birthday present, a Christmas package, a gift for an employee) is billed together with a cost that does not fall under the WKR or the eindheffing, such as shipping or handling. The gift goes to the WKR / personeelskosten ledger, the shipping to its own ledger (verzendkosten or algemene kosten).
  (c) A tip (fooi): always its own regel with btwCode "GEEN" and btwPercentage 0, because there is no BTW on a tip.
  (d) On a restaurant or catering bill, representation (food and drink) next to items that are not representation, when that changes the ledger.
  Each regel is an object {"omschrijving": short Dutch label (max 60 chars), "bedragIncl": gross amount of the line in the document's currency, "btwPercentage": 0, 9 or 21, "btwCode": same codes as above, "grootboekcode": a code from the list below, "soort": one of "product", "verzending", "fooi", "korting", "overig"}.
  Rules: combine similar items into one regel; at most 8 regels; the regels MUST add up to bedragInclBtw exactly; a discount (korting) is a positive amount subtracted by the other lines, never a negative regel; grootboekcode per regel ONLY from the list below, and when no suitable account exists use the same grootboekcode as the main suggestion.
- splitsAdvies: null when regels is empty. Otherwise an object {"reden": one of "wkr", "btw_tarieven", "fooi", "verzending_apart", "representatie", "overig", "toelichting": one short Dutch sentence (max 120 chars) that tells the user why the split is the right choice, e.g. "Het cadeau valt onder de WKR, de verzendkosten niet."}.`

// LedgerAccountInfo holds the code + description for prompt building.
type LedgerAccountInfo struct {
	Code         string
	Omschrijving string
}

func buildInvoicePrompt(accounts []LedgerAccountInfo) string {
	if len(accounts) == 0 {
		return invoiceSystemPromptBase + "\n\nAvailable tegenrekeningen (use ONLY these codes):\n" +
			"  * 4100 = Kantoorkosten\n  * 4200 = Huisvestingskosten\n  * 4300 = Vervoerskosten\n" +
			"  * 4400 = Verkoopkosten\n  * 4500 = Algemene kosten\n  * 4600 = Personeelskosten\n" +
			"  * 4700 = Afschrijvingen\n  * 1500 = Voorraad\n  If unsure, use 4500."
	}

	var sb strings.Builder
	sb.WriteString(invoiceSystemPromptBase)
	sb.WriteString("\n\nAvailable tegenrekeningen (use ONLY these codes):\n")
	for _, a := range accounts {
		sb.WriteString(fmt.Sprintf("  * %s = %s\n", a.Code, a.Omschrijving))
	}
	sb.WriteString("  If unsure, pick the most general cost account.")
	return sb.String()
}

const classifySystemPrompt = `You are a Dutch bookkeeping assistant for small businesses (ZZP/BV).
Given a bank transaction description and amount, suggest the correct grootboekrekening (ledger account) and BTW code.

Common grootboekrekeningen:
- 4100 Kantoorkosten: office supplies, software (SaaS), subscriptions
- 4200 Huisvestingskosten: rent, energy, water, internet
- 4300 Vervoerskosten: OV, fuel, parking, car lease
- 4400 Verkoopkosten: advertising, marketing, client entertainment
- 4500 Algemene kosten: insurance, legal, accounting fees, bank costs
- 4600 Personeelskosten: salaries, pension, training
- 4700 Afschrijvingen: equipment depreciation
- 1300 Debiteuren: customer payments received
- 1500 Voorraad: inventory purchases
- 8000 Omzet: revenue received
- 0600 Priveopname: owner withdrawals
- 0300 Rekening-courant: intercompany

BTW codes for purchases: HOOG_INK_21, LAAG_INK_9, GEEN
BTW codes for sales: HOOG_VERK_21, LAAG_VERK_9, GEEN

Belastingdienst rules:
- Bank fees, insurance, government fees = GEEN (no VAT)
- Most business purchases in NL = HOOG_INK_21
- Food/groceries for business = LAAG_INK_9
- Salary, pension, taxes = GEEN
- Subscription services from NL = HOOG_INK_21
- EU services (reverse charge) = VERL_INK

Transaction types (soort):
- Negative amount (money out): GeldUitgegeven, FactuurbetalingVerstuurd (if paying an invoice)
- Positive amount (money in): GeldOntvangen, FactuurbetalingOntvangen (if receiving payment)

Return ONLY valid JSON, no explanation:
{"grootboekcode": "4100", "btwCode": "HOOG_INK_21", "soort": "GeldUitgegeven", "omschrijving": "suggested description", "confidence": 0.85}`

// Service provides Claude API integration for invoice reading and transaction classification.
type Service struct{}

// NewService creates a new Claude service.
func NewService() *Service {
	return &Service{}
}

// ErrUnsupportedMediaType is returned by ReadInvoice when the file is not a
// PDF, JPEG or PNG. The message is Dutch and generic on purpose so handlers
// can pass it straight to the UI without leaking the offending media type.
var ErrUnsupportedMediaType = errors.New("Speedy kan alleen PDF-, JPG- en PNG-bestanden lezen.")

// normalizeMediaType reduces a Content-Type style value to a bare, lowercase
// media type: parameters ("; charset=binary") are dropped and the common
// non-standard "image/jpg" is mapped to "image/jpeg". Browsers, mail clients
// and e-boekhouden are not consistent here, so callers should never compare
// the raw string.
func normalizeMediaType(mediaType string) string {
	mt, _, _ := strings.Cut(mediaType, ";")
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "image/jpg" {
		return "image/jpeg"
	}
	return mt
}

// buildInvoiceContentBlock wraps a base64-encoded file in the Claude content
// block that matches its media type: a document block for PDFs, an image
// block for JPEG/PNG. Anything else returns ErrUnsupportedMediaType before a
// single token is spent.
func buildInvoiceContentBlock(mediaType, base64Data string) (anthropic.ContentBlockParamUnion, error) {
	switch normalizeMediaType(mediaType) {
	case "application/pdf":
		return anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{
			Data: base64Data,
		}), nil
	case "image/jpeg":
		return anthropic.NewImageBlock(anthropic.Base64ImageSourceParam{
			Data:      base64Data,
			MediaType: anthropic.Base64ImageSourceMediaTypeImageJPEG,
		}), nil
	case "image/png":
		return anthropic.NewImageBlock(anthropic.Base64ImageSourceParam{
			Data:      base64Data,
			MediaType: anthropic.Base64ImageSourceMediaTypeImagePNG,
		}), nil
	default:
		return anthropic.ContentBlockParamUnion{}, ErrUnsupportedMediaType
	}
}

// ReadInvoice sends a PDF, JPEG or PNG to Claude for structured data
// extraction. mediaType selects the content block (see
// buildInvoiceContentBlock); base64Data is the standard-base64 file body.
// If accounts is provided, Claude will only suggest codes from that list.
// The result is normalised with NormalizeDocumentType before it is returned.
//
// Errors are logged in English with full diagnostics (the actual unmarshal
// error, the response stop reason, and a preview of Claude's output) so
// production failures are debuggable from logs alone. The returned error
// is a clean Dutch message safe to surface in the UI — never the raw
// Claude response, which used to leak through the previous error format.
func (s *Service) ReadInvoice(ctx context.Context, apiKey string, mediaType string, base64Data string, accounts []LedgerAccountInfo) (*InvoiceData, error) {
	fileBlock, err := buildInvoiceContentBlock(mediaType, base64Data)
	if err != nil {
		return nil, err
	}

	client := anthropic.NewClient(option.WithAPIKey(apiKey))
	prompt := buildInvoicePrompt(accounts)

	msg, err := client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     anthropic.ModelClaudeSonnet5_5,
		MaxTokens: readInvoiceMaxTokens,
		// Extraction, not reasoning: low effort keeps the thinking short
		// (the API default is high). Thinking cannot be disabled on 5.5.
		OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortLow},
		// No temperature: API version 2026-10-21 (SDK v2) dropped sampling
		// parameters. Stable suggestions across re-uploads come from the
		// analysis cache keyed on the file hash (invoice:analyze).
		System: []anthropic.TextBlockParam{
			{Text: prompt},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(
				fileBlock,
				anthropic.NewTextBlock("Lees dit document en extraheer de gegevens als JSON."),
			),
		},
	})
	if err != nil {
		return nil, classifyAPIError(err)
	}

	// Detect truncation explicitly. Unlike batch classification we can't
	// split a single document response into halves, so we surface a
	// specific Dutch error that tells the user the invoice was too complex —
	// usually means there's a way to simplify (fewer line items, shorter
	// description) or the prompt itself needs tightening.
	if string(msg.StopReason) == "max_tokens" {
		log.Printf("Claude ReadInvoice hit max_tokens (limit=%d); response is truncated", readInvoiceMaxTokens)
		return nil, fmt.Errorf("Dit document bevat te veel gegevens om automatisch uit te lezen. Vul de gegevens zelf in of probeer een ander bestand.")
	}

	text := extractText(msg)
	if text == "" {
		log.Printf("Claude ReadInvoice returned no text content; stopReason=%s", msg.StopReason)
		return nil, fmt.Errorf("Geen antwoord van AI. Probeer het opnieuw.")
	}

	var invoice InvoiceData
	cleaned := cleanJSON(text)
	if err := json.Unmarshal([]byte(cleaned), &invoice); err != nil {
		log.Printf("Claude ReadInvoice unmarshal failed: err=%s stopReason=%s responseLen=%d",
			jsonErrClass(err), msg.StopReason, len(cleaned))
		return nil, fmt.Errorf("Het antwoord van AI was onleesbaar. Probeer het opnieuw of vul de gegevens zelf in.")
	}

	NormalizeDocumentType(&invoice)
	// The proposed lines and the advice are the user's document data: never
	// logged, only validated.
	NormalizeRegels(&invoice)
	return &invoice, nil
}

// ClassifyTransaction sends a bank transaction description to Claude for
// classification. Same logging/error-shape contract as ReadInvoice: English
// log lines with full diagnostics, Dutch user-facing error strings, no
// raw Claude output ever leaking back to the API consumer.
func (s *Service) ClassifyTransaction(ctx context.Context, apiKey string, req ClassifyRequest) (*ClassifyResult, error) {
	client := anthropic.NewClient(option.WithAPIKey(apiKey))

	userMsg := fmt.Sprintf(
		"Description: %q, Amount: %.2f, Counter account: %q, Date: %s",
		req.Omschrijving, req.Bedrag, req.Tegenrekening, req.Datum,
	)

	msg, err := client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     anthropic.ModelClaudeHaiku4_5,
		MaxTokens: classifyTransactionMaxTokens,
		System: []anthropic.TextBlockParam{
			{Text: classifySystemPrompt},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(userMsg)),
		},
	})
	if err != nil {
		return nil, classifyAPIError(err)
	}

	if string(msg.StopReason) == "max_tokens" {
		log.Printf("Claude ClassifyTransaction hit max_tokens (limit=%d); response truncated (descriptionLen=%d)",
			classifyTransactionMaxTokens, len(req.Omschrijving))
		return nil, fmt.Errorf("AI-suggestie kon niet worden voltooid. Probeer het opnieuw.")
	}

	text := extractText(msg)
	if text == "" {
		log.Printf("Claude ClassifyTransaction returned no text content; stopReason=%s", msg.StopReason)
		return nil, fmt.Errorf("Geen antwoord van AI. Probeer het opnieuw.")
	}

	var result ClassifyResult
	cleaned := cleanJSON(text)
	if err := json.Unmarshal([]byte(cleaned), &result); err != nil {
		log.Printf("Claude ClassifyTransaction unmarshal failed: err=%s stopReason=%s responseLen=%d",
			jsonErrClass(err), msg.StopReason, len(cleaned))
		return nil, fmt.Errorf("AI-suggestie kon niet worden verwerkt. Probeer het opnieuw.")
	}

	return &result, nil
}

// extractText returns the first text block from a Claude message response.
func extractText(msg *anthropic.Message) string {
	for _, block := range msg.Content {
		if block.Type == "text" {
			return block.Text
		}
	}
	return ""
}

// classifyAPIError maps Anthropic API errors to user-friendly Dutch messages.
func classifyAPIError(err error) error {
	msg := err.Error()
	if strings.Contains(msg, "credit balance") || strings.Contains(msg, "billing") {
		return fmt.Errorf("Je tegoed bij Anthropic is op. Vul het aan op console.anthropic.com/settings/plans.")
	}
	if strings.Contains(msg, "invalid_api_key") || strings.Contains(msg, "authentication") {
		return fmt.Errorf("Anthropic accepteert je API-sleutel niet. Controleer de sleutel bij Instellingen.")
	}
	if strings.Contains(msg, "rate_limit") {
		return fmt.Errorf("Te veel AI-verzoeken. Wacht even en probeer het opnieuw.")
	}
	if strings.Contains(msg, "overloaded") {
		return fmt.Errorf("Claude is momenteel overbelast. Probeer het over een minuut opnieuw.")
	}
	return fmt.Errorf("AI-verzoek mislukt: %w", err)
}

// cleanJSON strips markdown code fences if Claude wraps the JSON in them.
func cleanJSON(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```json") {
		s = strings.TrimPrefix(s, "```json")
		s = strings.TrimSuffix(s, "```")
		s = strings.TrimSpace(s)
	} else if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```")
		s = strings.TrimSuffix(s, "```")
		s = strings.TrimSpace(s)
	}
	return s
}
