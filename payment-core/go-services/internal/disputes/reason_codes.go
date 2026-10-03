package disputes

// Scheme-grade dispute reason-code automation.
//
// Closes audit finding: "dispute router exists; no scheme-grade reason-code
// automation". This module maps internal dispute types to external scheme
// reason codes (NIP transfer disputes, card chargebacks, ISO 20022
// camt.056 cancellation reason codes), assigns the correct response
// timeframe per code, and drives the automatic first response
// (accept / represent / request-info) based on transaction evidence.

import (
	"fmt"
	"time"
)

// SchemeReasonCode is an external scheme-facing dispute code.
type SchemeReasonCode string

const (
	// NIP / instant-payment rail codes (NIBSS-style)
	CodeNIPDuplicatePayment   SchemeReasonCode = "NIP-DUP-001"
	CodeNIPWrongBeneficiary   SchemeReasonCode = "NIP-BNF-002"
	CodeNIPValueNotReceived   SchemeReasonCode = "NIP-VNR-003"
	CodeNIPAmountMismatch     SchemeReasonCode = "NIP-AMT-004"
	CodeNIPUnauthorizedDebit  SchemeReasonCode = "NIP-UAD-005"
	// Card chargeback codes (scheme-aligned)
	CodeCardFraud             SchemeReasonCode = "CB-10.4"
	CodeCardServiceNotGiven   SchemeReasonCode = "CB-13.1"
	CodeCardCreditNotPosted   SchemeReasonCode = "CB-13.6"
	CodeCardDuplicate         SchemeReasonCode = "CB-12.6"
	// ISO 20022 camt.056 cancellation reason codes
	CodeISODuplicatePayment   SchemeReasonCode = "DUPL"
	CodeISOFraudulentOrigin   SchemeReasonCode = "FRAD"
	CodeISOIncorrectAmount    SchemeReasonCode = "AM09"
	CodeISOTechnicalProblem   SchemeReasonCode = "TECH"
	CodeISOCustomerRequest    SchemeReasonCode = "CUST"
)

// ReasonCodeRule describes one automated handling rule.
type ReasonCodeRule struct {
	Code            SchemeReasonCode
	DisputeType     DisputeType
	ISOCancelCode   SchemeReasonCode
	// ResponseSLA is the scheme-mandated maximum response time.
	ResponseSLA     time.Duration
	// AutoAction is the recommended first response given standard evidence.
	AutoAction      AutoAction
	// RequiresEvidence lists mandatory evidence before representment.
	RequiresEvidence []string
}

// AutoAction is the automated first-response disposition.
type AutoAction string

const (
	AutoAccept       AutoAction = "auto_accept"        // refund immediately
	AutoRepresent    AutoAction = "auto_represent"     // contest with evidence pack
	AutoRequestInfo  AutoAction = "auto_request_info"  // ask initiator for details
	AutoManualReview AutoAction = "auto_manual_review" // route to analyst queue
)

// reasonCodeTable is the scheme mapping (single source of truth).
var reasonCodeTable = map[DisputeType]ReasonCodeRule{
	DisputeTypeDuplicateTransaction: {
		Code: CodeNIPDuplicatePayment, DisputeType: DisputeTypeDuplicateTransaction,
		ISOCancelCode: CodeISODuplicatePayment, ResponseSLA: 24 * time.Hour,
		AutoAction: AutoAccept, // duplicate postings are objectively verifiable
		RequiresEvidence: []string{"ledger_posting_records"},
	},
	DisputeTypeWrongBeneficiary: {
		Code: CodeNIPWrongBeneficiary, DisputeType: DisputeTypeWrongBeneficiary,
		ISOCancelCode: CodeISOCustomerRequest, ResponseSLA: 48 * time.Hour,
		AutoAction: AutoRequestInfo,
		RequiresEvidence: []string{"name_enquiry_record", "payer_confirmation"},
	},
	DisputeTypeFailedPayout: {
		Code: CodeNIPValueNotReceived, DisputeType: DisputeTypeFailedPayout,
		ISOCancelCode: CodeISOTechnicalProblem, ResponseSLA: 24 * time.Hour,
		AutoAction: AutoAccept, // if payout never posted, reversal is mandatory
		RequiresEvidence: []string{"settlement_status_evidence"},
	},
	DisputeTypeAmountMismatch: {
		Code: CodeNIPAmountMismatch, DisputeType: DisputeTypeAmountMismatch,
		ISOCancelCode: CodeISOIncorrectAmount, ResponseSLA: 48 * time.Hour,
		AutoAction: AutoManualReview,
		RequiresEvidence: []string{"initiation_amount_record", "posting_amount_record"},
	},
	DisputeTypeUnauthorizedTransaction: {
		Code: CodeNIPUnauthorizedDebit, DisputeType: DisputeTypeUnauthorizedTransaction,
		ISOCancelCode: CodeISOFraudulentOrigin, ResponseSLA: 72 * time.Hour,
		AutoAction: AutoManualReview, // fraud claims always need an analyst
		RequiresEvidence: []string{"device_binding_record", "auth_factor_log", "fraud_score_snapshot"},
	},
	DisputeTypeServiceNotReceived: {
		Code: CodeCardServiceNotGiven, DisputeType: DisputeTypeServiceNotReceived,
		ISOCancelCode: CodeISOCustomerRequest, ResponseSLA: 120 * time.Hour,
		AutoAction: AutoRepresent,
		RequiresEvidence: []string{"fulfillment_evidence", "delivery_confirmation"},
	},
	DisputeTypeRefundRequest: {
		Code: CodeCardCreditNotPosted, DisputeType: DisputeTypeRefundRequest,
		ISOCancelCode: CodeISOCustomerRequest, ResponseSLA: 72 * time.Hour,
		AutoAction: AutoRequestInfo,
		RequiresEvidence: []string{"refund_policy_acknowledgement"},
	},
	DisputeTypeChargeback: {
		Code: CodeCardFraud, DisputeType: DisputeTypeChargeback,
		ISOCancelCode: CodeISOFraudulentOrigin, ResponseSLA: 120 * time.Hour,
		AutoAction: AutoManualReview,
		RequiresEvidence: []string{"3ds_eci_record", "avs_cvv_result", "device_fingerprint"},
	},
}

// RuleFor returns the scheme rule for a dispute type.
func RuleFor(t DisputeType) (ReasonCodeRule, error) {
	rule, ok := reasonCodeTable[t]
	if !ok {
		return ReasonCodeRule{}, fmt.Errorf("no scheme rule for dispute type %q", t)
	}
	return rule, nil
}

// AutomateFirstResponse applies the rule to a freshly created dispute:
// sets the scheme-facing deadline from the mandated SLA (tighter than the
// internal SLA where the scheme is stricter) and returns the auto-action
// the workflow engine should take.
func (s *DisputeService) AutomateFirstResponse(d *Dispute) (AutoAction, error) {
	rule, err := RuleFor(d.Type)
	if err != nil {
		return AutoManualReview, err
	}
	// Scheme SLA wins when stricter than the internal due date.
	schemeDeadline := d.CreatedAt.Add(rule.ResponseSLA)
	if schemeDeadline.Before(d.DueDate) {
		d.DueDate = schemeDeadline
	}
	return rule.AutoAction, nil
}

// EvidenceComplete reports whether all mandatory evidence for the rule is
// attached — representment may not be filed without it.
func EvidenceComplete(d *Dispute, rule ReasonCodeRule) bool {
	attached := make(map[string]bool, len(d.Evidence))
	for _, e := range d.Evidence {
		attached[string(e.Type)] = true
	}
	for _, required := range rule.RequiresEvidence {
		if !attached[required] {
			return false
		}
	}
	return true
}
