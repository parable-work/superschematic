package verify

import ir "github.com/parable-work/superschematic/ir"

// OneWayBooleans and OneWayNumbers are the build's oneWay types, for the
// external tests that hold them to the core's (D104).
var (
	OneWayBooleans = oneWayBooleans
	OneWayNumbers  = oneWayNumbers
)

// HoldTypes, LimitsTypes and IntegerSegments are the build's lists of the
// types Lease's maxHoldField, Retries' limitsField and a Budget meter's
// limitField and reserveField take, for the external tests that hold them
// to the core's (D104).
var (
	HoldTypes       = holdTypes
	LimitsTypes     = limitsTypes
	IntegerSegments = integerSegments
)

// OrderTypes are the build's types of Pool's order field, for the external
// test that holds them to the core's (D104).
var OrderTypes = orderTypes

// CheckProjections is the @projection part of Run on its own, for the
// external test that holds a projection over a loaded schema's released
// table (D139).
func CheckProjections(schema *ir.Schema) *Result {
	r := &Result{}
	checkProjections(schema, Input{}, r)
	return r
}
