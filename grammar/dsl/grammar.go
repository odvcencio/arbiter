package dsl

import (
	"github.com/odvcencio/gotreesitter/grammargen"
)

var (
	Str         = grammargen.Str
	Pat         = grammargen.Pat
	Sym         = grammargen.Sym
	Seq         = grammargen.Seq
	Choice      = grammargen.Choice
	Repeat      = grammargen.Repeat
	Repeat1     = grammargen.Repeat1
	Optional    = grammargen.Optional
	Token       = grammargen.Token
	ImmToken    = grammargen.ImmToken
	Field       = grammargen.Field
	Prec        = grammargen.Prec
	PrecLeft    = grammargen.PrecLeft
	PrecRight   = grammargen.PrecRight
	PrecDynamic = grammargen.PrecDynamic
	Alias       = grammargen.Alias
	Blank       = grammargen.Blank
	CommaSep    = grammargen.CommaSep
	CommaSep1   = grammargen.CommaSep1

	NewGrammar       = grammargen.NewGrammar
	GenerateLanguage = grammargen.GenerateLanguage
)

type Grammar = grammargen.Grammar
type Rule = grammargen.Rule

// ArbiterGrammar defines the arbiter rule engine DSL.
func ArbiterGrammar() *Grammar {
	g := NewGrammar("arb")

	// --- Source file ---
	g.Define("source_file", Repeat(
		Sym("_declaration"),
	))

	g.Define("_declaration", Choice(
		Sym("include_declaration"),
		Sym("import_declaration"),
		Sym("tag_declaration"),
		Sym("input_declaration"),
		Sym("feature_declaration"),
		Sym("fact_declaration"),
		Sym("outcome_declaration"),
		Sym("strategy_declaration"),
		Sym("worker_declaration"),
		Sym("const_declaration"),
		Sym("template_declaration"),
		Sym("arbiter_declaration"),
		Sym("rule_declaration"),
		Sym("expert_rule_declaration"),
		Sym("segment_declaration"),
		Sym("flag_declaration"),
		Sym("table_declaration"),
	))

	// --- Comments (extras — auto-skipped, full Unicode support) ---
	g.Define("comment", Token(Choice(
		Pat(`#[^\n\x00]*`),
		Pat(`//[^\n\x00]*`),
		Pat(`/\*([^*]|\*+[^*/])*\*+/`),
	)))

	g.Define("include_declaration", Seq(
		Str("include"),
		Field("path", Sym("string_literal")),
	))

	g.Define("import_declaration", Choice(
		Seq(Str("import"), Field("path", Sym("string_literal")), Str("as"), Field("alias", Sym("identifier"))),
		Seq(Str("import"), Field("path", Sym("string_literal"))),
	))

	g.Define("tag_declaration", Seq(
		Choice(Str("tag"), Str("tags")),
		Field("value", Sym("string_literal")),
	))

	g.Define("tag_clause", Seq(
		Choice(Str("tag"), Str("tags")),
		Field("value", Sym("string_literal")),
	))

	g.Define("qualified_name", Choice(
		Seq(Sym("identifier"), Str("."), Sym("identifier")),
		Sym("identifier"),
	))

	// --- Feature declaration ---
	g.Define("feature_declaration", Seq(
		Str("feature"),
		Field("name", Sym("identifier")),
		Str("from"),
		Field("source", Sym("string_literal")),
		Str("{"),
		Repeat(Sym("field_declaration")),
		Str("}"),
	))

	g.Define("field_declaration", Seq(
		Field("name", Sym("identifier")),
		Str(":"),
		Field("type", Sym("type_name")),
	))

	g.Define("fact_declaration", Seq(
		Str("fact"),
		Field("name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("schema_field_declaration")),
		Str("}"),
	))

	g.Define("outcome_declaration", Seq(
		Str("outcome"),
		Field("name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("schema_field_declaration")),
		Str("}"),
	))

	g.Define("schema_field_declaration", Seq(
		Field("name", Sym("identifier")),
		Optional(Field("optional", Str("?"))),
		Str(":"),
		Field("type", Sym("schema_type_name")),
	))

	g.Define("strategy_declaration", Seq(
		Str("strategy"),
		Field("name", Sym("identifier")),
		Str("returns"),
		Field("returns", Sym("identifier")),
		Str("{"),
		Repeat1(Sym("strategy_candidate")),
		Str("}"),
	))

	g.Define("strategy_candidate", Choice(
		Sym("strategy_when_candidate"),
		Sym("strategy_else_candidate"),
	))

	g.Define("strategy_when_candidate", Seq(
		Optional(Field("kill_switch", Sym("kill_switch"))),
		Repeat(Choice(Sym("active_from_clause"), Sym("active_until_clause"))),
		Optional(Field("rollout", Sym("rule_rollout"))),
		Field("condition", Sym("when_block")),
		Str("then"),
		Field("action_name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	g.Define("strategy_else_candidate", Seq(
		Str("else"),
		Field("action_name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	g.Define("worker_declaration", Seq(
		Str("worker"),
		Field("name", Sym("identifier")),
		Str("{"),
		Field("input", Sym("worker_input_clause")),
		Field("output", Sym("worker_output_clause")),
		Field("runtime", Sym("worker_runtime_clause")),
		Str("}"),
	))

	g.Define("worker_input_clause", Seq(
		Str("input"),
		Field("schema", Sym("identifier")),
	))

	g.Define("worker_output_clause", Seq(
		Str("output"),
		Field("schema", Sym("identifier")),
	))

	g.Define("worker_runtime_clause", Seq(
		Field("kind", Sym("worker_handler_kind")),
		Optional(Field("target", Sym("arbiter_target"))),
	))

	g.Define("worker_handler_kind", Choice(
		Sym("identifier"),
		Str("webhook"),
		Str("slack"),
		Str("exec"),
		Str("grpc"),
		Str("audit"),
		Str("stdout"),
	))

	g.Define("type_name", Choice(
		Str("number"),
		Str("string"),
		Str("bool"),
		Seq(Str("list"), Str("<"), Sym("type_name"), Str(">")),
	))

	g.Define("schema_type_name", Choice(
		Sym("parameterized_number_type"),
		Sym("parameterized_decimal_type"),
		Str("number"),
		Str("decimal"),
		Str("string"),
		Str("bool"),
		Str("boolean"),
		Str("timestamp"),
	))

	// --- Input declaration ---
	// Either an inline block (`input { ... }`) or a reference to an external
	// schema the program already owns (`input from proto "x.proto" message "pkg.Msg"`).
	g.Define("input_declaration", Choice(
		Seq(
			Str("input"),
			Str("{"),
			Repeat(Sym("input_field")),
			Str("}"),
		),
		Seq(
			Str("input"),
			Str("from"),
			Str("proto"),
			Field("path", Sym("string_literal")),
			Str("message"),
			Field("message", Sym("string_literal")),
		),
		Seq(
			Str("input"),
			Str("from"),
			Str("go"),
			Field("go_path", Sym("string_literal")),
			Str("type"),
			Field("go_type", Sym("string_literal")),
		),
	))

	g.Define("input_field", Seq(
		Field("name", Sym("identifier")),
		Optional(Field("optional", Str("?"))),
		Str(":"),
		Choice(
			Seq(Str("{"), Repeat(Sym("input_field")), Str("}")),
			Field("type", Sym("input_field_type")),
		),
	))

	g.Define("input_field_type", Choice(
		Sym("parameterized_number_type"),
		Sym("parameterized_decimal_type"),
		Seq(Str("list"), Str("<"), Sym("input_field_type"), Str(">")),
		Str("number"),
		Str("decimal"),
		Str("string"),
		Str("bool"),
		Str("boolean"),
		Str("timestamp"),
	))

	// --- Const declaration ---
	g.Define("const_declaration", Seq(
		Str("const"),
		Field("name", Sym("identifier")),
		Str("="),
		Field("value", Sym("_expr")),
	))

	// A template is a parameterized expression macro, inlined at each call site
	// with arguments substituted for parameters: `template Name(a, b) = <expr>`.
	g.Define("template_declaration", Seq(
		Str("template"),
		Field("name", Sym("identifier")),
		Str("("),
		Optional(CommaSep1(Field("param", Sym("identifier")))),
		Optional(Str(",")),
		Str(")"),
		Str("="),
		Field("value", Sym("_expr")),
	))

	g.Define("arbiter_declaration", Seq(
		Str("arbiter"),
		Field("name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("_arbiter_body")),
		Str("}"),
	))

	g.Define("_arbiter_body", Choice(
		Sym("arbiter_poll_clause"),
		Sym("arbiter_stream_clause"),
		Sym("arbiter_schedule_clause"),
		Sym("arbiter_source_clause"),
		Sym("arbiter_checkpoint_clause"),
		Sym("arbiter_handler_clause"),
	))

	g.Define("arbiter_poll_clause", Seq(
		Str("poll"),
		Field("interval", Sym("duration_literal")),
	))

	g.Define("arbiter_stream_clause", Seq(
		Str("stream"),
		Field("target", Sym("arbiter_target")),
	))

	g.Define("arbiter_schedule_clause", Seq(
		Str("schedule"),
		Field("expr", Sym("string_literal")),
		Optional(Seq(
			Str("source"),
			Field("target", Sym("arbiter_target")),
		)),
	))

	g.Define("arbiter_source_clause", Seq(
		Str("source"),
		Field("target", Sym("arbiter_target")),
	))

	g.Define("arbiter_checkpoint_clause", Seq(
		Str("checkpoint"),
		Field("target", Sym("arbiter_target")),
	))

	g.Define("arbiter_handler_clause", Seq(
		Str("on"),
		Field("outcome", Choice(Sym("identifier"), Sym("arbiter_wildcard"))),
		Optional(Field("filter", Sym("arbiter_handler_filter"))),
		Field("kind", Sym("arbiter_handler_kind")),
		Optional(Field("target", Sym("arbiter_target"))),
	))

	g.Define("arbiter_handler_filter", Seq(
		Str("where"),
		Field("expr", Sym("_expr")),
	))

	g.Define("arbiter_handler_kind", Choice(
		Sym("identifier"),
		Str("webhook"),
		Str("slack"),
		Str("chain"),
		Str("exec"),
		Str("worker"),
		Str("grpc"),
		Str("audit"),
		Str("stdout"),
	))

	g.Define("arbiter_wildcard", Str("*"))
	g.Define("arbiter_target", Choice(Sym("identifier"), Sym("slack_channel_literal"), Sym("resource_literal"), Sym("string_literal")))

	// --- Rule declaration ---
	g.Define("rule_declaration", Seq(
		Str("rule"),
		Field("name", Sym("identifier")),
		Repeat(Choice(
			Sym("rule_priority"),
			Sym("tag_clause"),
		)),
		Str("{"),
		Optional(Field("kill_switch", Sym("kill_switch"))),
		Repeat(Choice(Sym("rule_requires"), Sym("rule_excludes"), Sym("active_from_clause"), Sym("active_until_clause"))),
		Optional(Field("rollout", Sym("rule_rollout"))),
		Field("condition", Sym("when_block")),
		Field("action", Sym("then_block")),
		Optional(Field("fallback", Sym("otherwise_block"))),
		Str("}"),
	))

	g.Define("rule_priority", Seq(
		Str("priority"),
		Field("priority", Sym("number_literal")),
	))

	g.Define("rule_requires", Seq(
		Str("requires"),
		Field("name", Sym("qualified_name")),
	))

	g.Define("rule_excludes", Seq(
		Str("excludes"),
		Field("name", Sym("qualified_name")),
	))

	g.Define("rule_rollout", Seq(
		Str("rollout"),
		Optional(Str("percent")),
		Field("value", Sym("number_literal")),
		Optional(Seq(
			Str("by"),
			Field("subject", Choice(Sym("member_expr"), Sym("identifier"))),
		)),
		Optional(Seq(
			Str("namespace"),
			Field("namespace", Sym("string_literal")),
		)),
	))

	g.Define("active_from_clause", Seq(
		Str("active_from"),
		Field("value", Sym("timestamp_literal")),
	))

	g.Define("active_until_clause", Seq(
		Str("active_until"),
		Field("value", Sym("timestamp_literal")),
	))

	g.Define("expert_rule_declaration", Seq(
		Str("expert"),
		Str("rule"),
		Field("name", Sym("identifier")),
		Repeat(Choice(
			Sym("expert_rule_priority"),
			Sym("per_fact"),
			Sym("expert_rule_cooldown"),
			Sym("expert_rule_debounce"),
			Sym("tag_clause"),
		)),
		Str("{"),
		Optional(Field("kill_switch", Sym("kill_switch"))),
		Optional(Field("no_loop", Sym("no_loop"))),
		Optional(Field("stable", Sym("stable"))),
		Repeat(Choice(Sym("rule_requires"), Sym("rule_excludes"))),
		Optional(Field("activation_group", Sym("expert_activation_group"))),
		Optional(Field("rollout", Sym("rule_rollout"))),
		Field("condition", Sym("expert_when_block")),
		Field("action", Sym("expert_then_block")),
		Str("}"),
	))

	g.Define("expert_rule_priority", Seq(
		Str("priority"),
		Field("priority", Sym("number_literal")),
	))

	g.Define("expert_rule_cooldown", Seq(
		Str("cooldown"),
		Field("duration", Sym("temporal_duration_literal")),
	))

	g.Define("expert_rule_debounce", Seq(
		Str("debounce"),
		Field("duration", Sym("temporal_duration_literal")),
	))

	// when_block allows three forms:
	//   when { expr }                      — inline condition only
	//   when segment foo { expr }          — segment + inline condition
	//   when segment foo                   — segment-only (no inline expr required)
	g.Define("when_block", Choice(
		// Segment-only form: when segment <name>  (no braces)
		Seq(
			Str("when"),
			Str("segment"),
			Field("segment", Sym("qualified_name")),
		),
		// Inline form (with optional segment): when [segment <name>] { expr }
		Seq(
			Str("when"),
			Optional(Seq(
				Str("segment"),
				Field("segment", Sym("qualified_name")),
			)),
			Str("{"),
			Repeat(Sym("let_binding")),
			Field("expr", Sym("_expr")),
			Str("}"),
		),
	))

	g.Define("expert_when_block", Seq(
		Str("when"),
		Optional(Seq(
			Str("segment"),
			Field("segment", Sym("qualified_name")),
		)),
		Str("{"),
		Repeat(Sym("let_binding")),
		Choice(
			Field("expr", Sym("_expr")),
			Field("bindings", Sym("expert_binding_clause")),
		),
		Str("}"),
		Optional(Choice(
			Sym("expert_when_for"),
			Sym("expert_when_within"),
			Sym("expert_when_stable_for"),
		)),
	))

	g.Define("expert_when_for", Seq(
		Str("for"),
		Field("duration", Sym("temporal_duration_literal")),
	))

	g.Define("expert_when_within", Seq(
		Str("within"),
		Field("duration", Sym("temporal_duration_literal")),
	))

	g.Define("expert_when_stable_for", Seq(
		Str("stable_for"),
		Field("cycles", Sym("number_literal")),
		Str("cycles"),
	))

	g.Define("expert_binding_clause", Seq(
		Repeat1(Sym("expert_binding")),
		Field("where", Sym("expert_where_block")),
	))

	g.Define("expert_binding", Seq(
		Str("bind"),
		Field("name", Sym("identifier")),
		Str("in"),
		Field("source", Sym("_value_expr")),
	))

	g.Define("let_binding", Seq(
		Str("let"),
		Field("name", Sym("identifier")),
		Str("="),
		Field("value", Choice(Sym("lookup_expr"), Sym("_expr"))),
	))

	// --- Lookup expression (only valid as a let binding value) ---
	g.Define("lookup_expr", Seq(
		Str("lookup"),
		Field("table", Sym("identifier")),
		Optional(Field("where", Sym("lookup_where_clause"))),
		Optional(Field("order", Sym("lookup_order_clause"))),
		Optional(Field("else", Sym("lookup_else_clause"))),
	))

	g.Define("lookup_where_clause", Seq(
		Str("where"),
		Field("expr", Sym("_expr")),
	))

	g.Define("lookup_order_clause", Seq(
		Str("order"),
		Str("by"),
		Field("column", Sym("identifier")),
		Field("direction", Choice(Str("asc"), Str("desc"))),
	))

	g.Define("lookup_else_clause", Seq(
		Str("else"),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	g.Define("expert_where_block", Seq(
		Str("where"),
		Str("{"),
		Field("expr", Sym("_expr")),
		Str("}"),
	))

	g.Define("then_block", Seq(
		Str("then"),
		Field("action_name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("let_binding")),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	g.Define("otherwise_block", Seq(
		Str("otherwise"),
		Field("action_name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("let_binding")),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	g.Define("expert_then_block", Seq(
		Str("then"),
		Field("kind", Choice(Str("assert"), Str("emit"), Str("retract"), Str("modify"))),
		Field("action_name", Sym("identifier")),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Optional(Field("set_block", Sym("expert_set_block"))),
		Str("}"),
	))

	g.Define("expert_set_block", Seq(
		Str("set"),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	g.Define("no_loop", Str("no_loop"))
	g.Define("stable", Str("stable"))
	g.Define("per_fact", Str("per_fact"))

	g.Define("expert_activation_group", Seq(
		Str("activation_group"),
		Field("name", Sym("identifier")),
	))

	g.Define("param_assignment", Seq(
		Field("key", Sym("identifier")),
		Str(":"),
		Field("value", Sym("_expr")),
		Optional(Str(",")),
	))

	// --- Segment declaration ---
	g.Define("segment_declaration", Seq(
		Str("segment"),
		Field("name", Sym("identifier")),
		Str("{"),
		Field("condition", Sym("_expr")),
		Str("}"),
	))

	// --- Flag declaration ---
	g.Define("flag_declaration", Seq(
		Str("flag"),
		Field("name", Sym("identifier")),
		Repeat(Sym("tag_clause")),
		Optional(Seq(Str("type"), Field("flag_type", Choice(Str("boolean"), Str("multivariate"))))),
		Optional(Seq(Str("default"), Field("default_value", Sym("_primary")))),
		Optional(Field("kill_switch", Sym("kill_switch"))),
		Str("{"),
		Repeat(Sym("_flag_body")),
		Str("}"),
	))

	g.Define("_flag_body", Choice(
		Sym("flag_metadata"),
		Sym("flag_requires"),
		Sym("flag_rule"),
		Sym("variant_declaration"),
		Sym("defaults_block"),
	))

	// variant "treatment" { key: value, ... }
	g.Define("variant_declaration", Seq(
		Str("variant"),
		Field("name", Sym("string_literal")),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	// defaults { key: value, ... } — inherited by all variants
	g.Define("defaults_block", Seq(
		Str("defaults"),
		Str("{"),
		Repeat(Sym("param_assignment")),
		Str("}"),
	))

	// owner: "oscar", ticket: "ENG-1234", etc.
	g.Define("flag_metadata", Seq(
		Field("key", Sym("identifier")),
		Str(":"),
		Field("value", Sym("string_literal")),
	))

	// requires payments_enabled
	g.Define("flag_requires", Seq(
		Str("requires"),
		Field("flag_name", Sym("qualified_name")),
	))

	// [rollout N] when segment_name then "variant"
	// [rollout N] when { expr } then "variant"
	// [rollout N] when segment_name { expr } then "variant"
	g.Define("flag_rule", Seq(
		Optional(Str("else")),
		Repeat(Choice(Sym("active_from_clause"), Sym("active_until_clause"))),
		Optional(Field("rollout", Sym("rule_rollout"))),
		Str("when"),
		Field("condition", Choice(
			Seq(Field("segment", Sym("identifier")), Str("{"), Field("expr", Sym("_expr")), Str("}")), // segment + inline
			Sym("identifier"), // segment reference only
			Seq(Str("{"), Field("expr", Sym("_expr")), Str("}")), // inline condition only
		)),
		Choice(
			Seq(
				Str("then"),
				Field("variant", Sym("_primary")),
			),
			Field("split", Sym("flag_split_block")),
		),
	))

	g.Define("flag_split_block", Seq(
		Str("split"),
		Optional(Seq(
			Str("by"),
			Field("subject", Choice(Sym("member_expr"), Sym("identifier"))),
		)),
		Optional(Seq(
			Str("namespace"),
			Field("namespace", Sym("string_literal")),
		)),
		Str("{"),
		Repeat1(Sym("flag_split_weight")),
		Str("}"),
	))

	g.Define("flag_split_weight", Seq(
		Field("variant", Sym("string_literal")),
		Str(":"),
		Field("weight", Sym("number_literal")),
		Optional(Str(",")),
	))

	// kill_switch as named node so it appears in the CST
	g.Define("kill_switch", Seq(
		Str("kill_switch"),
		Optional(Field("state", Sym("toggle_state"))),
	))
	g.Define("toggle_state", Choice(Str("on"), Str("off")))

	// --- Expression hierarchy ---
	// Precedence, loosest first: or, and, not, conditions (comparisons and
	// collection, string, range and null operators), then arithmetic.
	// Each operator takes operands from its own tier or a tighter one, so the
	// grammar itself fixes grouping and left association:
	// `a and not b or c` is `((a and (not b)) or c)`. Do not rely on
	// precedence numbers or declared conflicts for this; the parser generator
	// once resolved them so that `a and not b and c` parsed as
	// `a and (not (b and c))`.
	// Comparisons only accept _value_expr on left/right so that
	// `a >= 18 and b == true` parses as `(a >= 18) and (b == true)`.

	g.Define("_expr", Choice(Sym("or_expr"), Sym("_and_value")))
	g.Define("_and_value", Choice(Sym("and_expr"), Sym("_unary_value")))
	g.Define("_unary_value", Choice(Sym("not_expr"), Sym("_cond_expr")))

	// _cond_expr: comparisons and operators (no logical)
	g.Define("_cond_expr", Choice(
		Sym("comparison_expr"),
		Sym("in_expr"),
		Sym("not_in_expr"),
		Sym("contains_expr"),
		Sym("not_contains_expr"),
		Sym("retains_expr"),
		Sym("not_retains_expr"),
		Sym("subset_of_expr"),
		Sym("superset_of_expr"),
		Sym("vague_contains_expr"),
		Sym("starts_with_expr"),
		Sym("ends_with_expr"),
		Sym("matches_expr"),
		Sym("between_expr"),
		Sym("is_null_expr"),
		Sym("is_not_null_expr"),
		Sym("join_expr"),
		Sym("quantifier_expr"),
		Sym("_value_expr"),
	))

	// _value_expr: arithmetic tiers, aggregates and primaries only
	g.Define("_value_expr", Choice(Sym("math_expr"), Sym("_product_value")))
	g.Define("_product_value", Choice(Sym("product_expr"), Sym("_arithmetic_primary")))
	g.Define("_arithmetic_primary", Choice(Sym("aggregate_expr"), Sym("_primary")))

	// Logical operators. The right operand of `or` and `and` comes from the
	// next tighter tier, which makes both left-associative; `not` applies to
	// one condition or another `not`.
	g.Define("or_expr", PrecLeft(1, Seq(
		Field("left", Sym("_expr")),
		Str("or"),
		Field("right", Sym("_and_value")),
	)))

	g.Define("and_expr", PrecLeft(2, Seq(
		Field("left", Sym("_and_value")),
		Str("and"),
		Field("right", Sym("_unary_value")),
	)))

	g.Define("not_expr", PrecRight(3, Seq(
		Str("not"),
		Field("operand", Sym("_unary_value")),
	)))

	// Comparison — left/right are _value_expr (no logical operators)
	g.Define("_ge_op", Token(Seq(Str(">"), Str("="))))
	g.Define("_le_op", Token(Seq(Str("<"), Str("="))))
	g.Define("_ne_op", Token(Seq(Str("!"), Str("="))))

	g.Define("comparison_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")),
		Field("op", Choice(
			Str("=="), Sym("_ne_op"),
			Sym("_ge_op"), Sym("_le_op"),
			Str(">"), Str("<"),
		)),
		Field("right", Sym("_value_expr")),
	)))

	// Collection operators — operands are _value_expr
	g.Define("in_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("in"), Field("right", Sym("_value_expr")),
	)))
	g.Define("not_in_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("not"), Str("in"), Field("right", Sym("_value_expr")),
	)))
	g.Define("contains_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("contains"), Field("right", Sym("_value_expr")),
	)))
	g.Define("not_contains_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("not"), Str("contains"), Field("right", Sym("_value_expr")),
	)))
	g.Define("retains_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("retains"), Field("right", Sym("_value_expr")),
	)))
	g.Define("not_retains_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("not"), Str("retains"), Field("right", Sym("_value_expr")),
	)))
	g.Define("subset_of_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("subset_of"), Field("right", Sym("_value_expr")),
	)))
	g.Define("superset_of_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("superset_of"), Field("right", Sym("_value_expr")),
	)))
	g.Define("vague_contains_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("vague_contains"), Field("right", Sym("_value_expr")),
	)))

	// String operators — operands are _value_expr
	g.Define("starts_with_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("starts_with"), Field("right", Sym("_value_expr")),
	)))
	g.Define("ends_with_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("ends_with"), Field("right", Sym("_value_expr")),
	)))
	g.Define("matches_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("matches"), Field("right", Sym("_value_expr")),
	)))

	// Range: x between [1, 10]
	g.Define("between_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")),
		Str("between"),
		Field("open", Choice(Str("["), Str("("))),
		Field("low", Sym("_value_expr")),
		Str(","),
		Field("high", Sym("_value_expr")),
		Field("close", Choice(Str("]"), Str(")"))),
	)))

	// Null checks — left is _value_expr
	g.Define("is_null_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("is"), Str("null"),
	)))
	g.Define("is_not_null_expr", PrecLeft(4, Seq(
		Field("left", Sym("_value_expr")), Str("is"), Str("not"), Str("null"),
	)))

	// Math binds tighter than comparisons. Restrict each right operand to
	// the next tier so precedence and left associativity do not depend on
	// the parser generator resolving ambiguous recursive productions.
	g.Define("math_expr", PrecLeft(5, Seq(
		Field("left", Sym("_value_expr")),
		Field("op", Choice(Str("+"), Str("-"))),
		Field("right", Sym("_product_value")),
	)))
	g.Define("product_expr", PrecLeft(6, Seq(
		Field("left", Sym("_product_value")),
		Field("op", Choice(Str("*"), Str("/"), Str("%"))),
		Field("right", Sym("_arithmetic_primary")),
	)))

	// Quantifiers: any/all/none x in collection { body }
	g.Define("quantifier_expr", Seq(
		Field("quantifier", Choice(Str("any"), Str("all"), Str("none"))),
		Field("var", Sym("identifier")),
		Str("in"),
		Field("collection", Sym("_expr")),
		Str("{"),
		Field("body", Sym("_expr")),
		Str("}"),
	))

	g.Define("join_expr", Choice(
		Sym("join_expr_full"),
		Sym("join_expr_shorthand"),
	))

	g.Define("join_expr_full", Seq(
		Str("join"),
		Sym("join_binding"),
		Repeat1(Seq(Str(","), Sym("join_binding"))),
		Optional(Sym("join_including_self")),
		Str("on"),
		Field("predicate", Sym("_expr")),
		Str("{"),
		Field("body", Sym("_expr")),
		Str("}"),
	))

	g.Define("join_expr_shorthand", Seq(
		Str("join"),
		Field("left_binding", Sym("join_binding")),
		Str(","),
		Field("right_binding", Sym("join_binding")),
		Optional(Sym("join_including_self")),
		Str("on"),
		Str("."),
		Field("field", Sym("identifier")),
		Str("{"),
		Field("body", Sym("_expr")),
		Str("}"),
	))

	g.Define("join_binding", Seq(
		Field("alias", Sym("identifier")),
		Str(":"),
		Field("fact_type", Sym("identifier")),
	))

	g.Define("join_including_self", Str("including_self"))

	g.Define("aggregate_expr", Seq(
		Field("function", Sym("identifier")),
		Str("("),
		Choice(
			Seq(
				Field("value_expr", Sym("_value_expr")),
				Str("for"),
				Field("var", Sym("identifier")),
				Str("in"),
				Field("collection", Sym("_expr")),
			),
			Seq(
				Field("var", Sym("identifier")),
				Str("in"),
				Field("collection", Sym("_expr")),
			),
		),
		Str(")"),
	))

	g.Define("call_expr", Seq(
		Field("function", Sym("identifier")),
		Str("("),
		Optional(CommaSep1(Sym("_expr"))),
		Optional(Str(",")),
		Str(")"),
	))

	// --- Primaries ---
	g.Define("_primary", Choice(
		Sym("call_expr"),
		Sym("member_expr"),
		Sym("timestamp_literal"),
		Sym("temporal_duration_literal"),
		Sym("decimal_literal"),
		Sym("quantity_literal"),
		Sym("number_literal"),
		Sym("string_literal"),
		Sym("bool_literal"),
		Sym("list_literal"),
		Sym("paren_expr"),
		Sym("secret_ref"),
		Sym("identifier"),
	))

	// secret("path/to/secret") — resolved at runtime, never stored in plaintext
	g.Define("secret_ref", Seq(
		Str("secret"),
		Str("("),
		Field("ref", Sym("string_literal")),
		Str(")"),
	))

	g.Define("member_expr", PrecLeft(8, Seq(
		Field("object", Choice(Sym("member_expr"), Sym("identifier"))),
		Str("."),
		Field("field", Sym("identifier")),
	)))

	g.Define("paren_expr", Seq(
		Str("("), Field("expr", Sym("_expr")), Str(")"),
	))

	g.Define("list_literal", Seq(
		Str("["), Optional(Seq(CommaSep1(Sym("_expr")), Optional(Str(",")))), Str("]"),
	))

	// --- Terminals ---
	g.Define("identifier", Pat(`[a-zA-Z_][a-zA-Z0-9_]*`))
	g.Define("parameterized_number_type", Token(Pat(`number<[a-zA-Z_][a-zA-Z0-9_]*>`)))
	g.Define("parameterized_decimal_type", Token(Pat(`decimal<[a-zA-Z_][a-zA-Z0-9_]*>`)))
	g.Define("timestamp_literal", Token(Pat(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:[0-9]{2})`)))
	g.Define("decimal_literal", signedLiteral(Pat(`[0-9]+(\.[0-9]+)?[ \t]+(?:USD|EUR|GBP|JPY|CNY|CHF|CAD|AUD|BTC|ETH|SOL|USDC|USDT)`)))
	// The % token is exclusively remainder. Percentage quantities use pct;
	// otherwise "7 % 3" can become a quantity plus an ignored trailing value.
	g.Define("quantity_literal", signedLiteral(Pat(`[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?[ \t]+(?:gal/min|L/min|L/hr|m3/s|fl_oz|km/h|m/s|mm2|cm2|km2|m2|kWh|kHz|MHz|GHz|mL|kPa|hPa|atm|psi|pct|ppm|ppb|acre|mph|min|hr|ms|mm|cm|km|in|ft|yd|mi|mg|kg|lb|oz|Pa|bar|ha|kn|mA|mV|kV|kW|MW|cal|kJ|kcal|Hz|KB|MB|GB|TB|gal|L|C|F|K|m|g|s|d|A|V|W|J|B|hp)`)))
	g.Define("number_literal", signedLiteral(Pat(`[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?`)))
	g.Define("unit_literal", Pat(`(?:gal/min|L/min|L/hr|m3/s|fl_oz|km/h|m/s|mm2|cm2|km2|m2|kWh|kHz|MHz|GHz|mL|kPa|hPa|atm|psi|pct|ppm|ppb|acre|mph|min|hr|ms|mm|cm|km|in|ft|yd|mi|mg|kg|lb|oz|Pa|bar|ha|kn|mA|mV|kV|kW|MW|cal|kJ|kcal|Hz|KB|MB|GB|TB|gal|L|C|F|K|m|g|s|d|A|V|W|J|B|hp)`))
	g.Define("duration_literal", Pat(`([0-9]+(ns|us|µs|ms|s|m|h))+`))
	g.Define("temporal_duration_literal", Token(Pat(`[0-9]+(\.[0-9]+)?(ms|s|m|hr|h|d)`)))
	g.Define("string_literal", Pat(`"[^"]*"`))
	g.Define("slack_channel_literal", Token(Prec(1, Pat(`#[^\s{}"]+`))))
	g.Define("resource_literal", Pat(`[^\s{}"#]+`))
	g.Define("bool_literal", Choice(Str("true"), Str("false")))

	// --- Table declaration ---
	// table ladder {
	//     height: number | bitrate: string | preset: string
	//     1080           | "6500k"         | "p3"
	// }
	g.Define("table_column_header", Seq(
		Field("name", Sym("identifier")),
		Str(":"),
		Field("type", Sym("schema_type_name")),
	))

	g.Define("table_header_row", Seq(
		Sym("table_column_header"),
		Repeat(Seq(Str("|"), Sym("table_column_header"))),
	))

	g.Define("table_data_row", Seq(
		Field("value", Sym("_literal")),
		Repeat(Seq(Str("|"), Field("value", Sym("_literal")))),
	))

	g.Define("_literal", Choice(
		Sym("number_literal"),
		Sym("string_literal"),
		Sym("bool_literal"),
		Sym("decimal_literal"),
	))

	g.Define("table_declaration", Seq(
		Str("table"),
		Field("name", Sym("identifier")),
		Str("{"),
		Field("header", Sym("table_header_row")),
		Repeat(Field("row", Sym("table_data_row"))),
		Str("}"),
	))

	// Extras: whitespace and comments
	g.SetExtras(Pat(`[ \t\r\n]+`), Sym("comment"))

	g.SetWord("identifier")

	// --- Conflicts ---
	// Exactly the conflicts tree-sitter's own generator needs to accept the
	// exported grammar.json; it reports none of them as unnecessary. Keep the
	// expression tiers out of this list: a declared conflict there keeps both
	// parses alive and lets the runtime choose the grouping.
	g.SetConflicts(
		// `schedule "..." source ...`: the source can end the schedule clause
		// or start a separate source clause.
		[]string{"arbiter_schedule_clause"},
		// `name(x in xs)`: an aggregate or a call whose argument is `x in xs`.
		[]string{"aggregate_expr", "_primary"},
		[]string{"aggregate_expr", "call_expr", "_primary"},
		// `join a: A, b: B on ...`: full form or shorthand until after `on`.
		[]string{"join_expr_full", "join_expr_shorthand"},
	)

	g.EnableLRSplitting = true

	return g
}

// Keep the sign out of numeric tokens. Otherwise maximal munch can consume
// "-3" as a new literal after "10", discarding the subtraction. The immediate
// token preserves adjacent signed-literal syntax, including units and currencies.
func signedLiteral(unsigned *Rule) *Rule {
	return Choice(Token(unsigned), Seq(Str("-"), ImmToken(unsigned)))
}
