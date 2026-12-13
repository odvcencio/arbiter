// compiler/jsonloader.go
package compiler

import (
	"encoding/json"
	"fmt"

	"m31labs.dev/arbiter/intern"
)

// JSONRuleInput holds the raw JSON strings for one rule.
type JSONRuleInput struct {
	Name      string
	Priority  int
	Condition string
	Action    string
}

// CompileJSONRule compiles a single Arishem-format JSON rule into bytecode.
func CompileJSONRule(name string, priority int, condJSON, actJSON string) (*CompiledRuleset, error) {
	return CompileJSONBatch([]JSONRuleInput{{name, priority, condJSON, actJSON}})
}

// CompileJSONBatch compiles multiple Arishem-format JSON rules into a single
// CompiledRuleset, sharing a constant pool across all rules.
func CompileJSONBatch(rules []JSONRuleInput) (*CompiledRuleset, error) {
	c := &jsonCompiler{
		pool: intern.NewPoolWithCap(len(rules)*4, 0),
	}
	if len(rules) > 0 {
		c.rules = make([]RuleHeader, 0, len(rules))
		c.actions = make([]ActionEntry, 0, len(rules))
		c.code = make([]byte, 0, len(rules)*8*InstrSize)
	}

	for _, r := range rules {
		if err := c.compileRule(r); err != nil {
			return nil, fmt.Errorf("rule %s: %w", r.Name, err)
		}
		if err := c.pool.Err(); err != nil {
			return nil, fmt.Errorf("constant pool: %w", err)
		}
	}

	return &CompiledRuleset{
		Constants:    c.pool,
		Instructions: c.code,
		Rules:        c.rules,
		Actions:      c.actions,
	}, nil
}

type jsonCompiler struct {
	pool    *intern.Pool
	code    []byte
	rules   []RuleHeader
	actions []ActionEntry
}

// jsonConstNode is a {"StrConst": ...}, {"NumConst": ...} or
// {"BoolConst": ...} object. Pointer fields distinguish a present
// zero value ("" / 0 / false) from an absent field.
type jsonConstNode struct {
	StrConst  *string  `json:"StrConst"`
	NumConst  *float64 `json:"NumConst"`
	BoolConst *bool    `json:"BoolConst"`
}

// jsonCondNode is one Arishem JSON condition/value object. Condition forms
// ("OpLogic", "Operator", "ForeachOperator") and value forms ("VarExpr",
// "Const", "ConstList") share this shape because a node in one position
// can fall back to the other interpretation, exactly as the previous
// map-based compiler allowed. Pointer fields mark presence, so an absent
// field is not confused with a present empty one. Conditions and
// ConstList are pointers to slices for the same reason: absent differs
// from a present empty array.
type jsonCondNode struct {
	OpLogic    *string           `json:"OpLogic"`
	Conditions *[]*jsonCondNode  `json:"Conditions"`
	Operator   *string           `json:"Operator"`
	Lhs        *jsonCondNode     `json:"Lhs"`
	Rhs        *jsonCondNode     `json:"Rhs"`
	MathExpr   *jsonCondNode     `json:"MathExpr"`
	VarExpr    *string           `json:"VarExpr"`
	Const      *jsonConstNode    `json:"Const"`
	ConstList  *[]*jsonConstNode `json:"ConstList"`

	// ForeachOperator is kept raw: its mere presence selects the foreach
	// form whatever its JSON value, as before. The other foreach fields
	// are typed.
	ForeachOperator json.RawMessage `json:"ForeachOperator"`
	ForeachLogic    string          `json:"ForeachLogic"`
	ForeachVar      *string         `json:"ForeachVar"`
	Condition       *jsonCondNode   `json:"Condition"`
}

// jsonValueNode is a condition node in a value position (an operand or an
// action parameter). It is the same JSON object shape.
type jsonValueNode = jsonCondNode

// jsonActionNode is one Arishem JSON action object.
type jsonActionNode struct {
	ActionName *string                 `json:"ActionName"`
	ParamMap   map[string]*jsonValueNode `json:"ParamMap"`
}

func (c *jsonCompiler) compileRule(r JSONRuleInput) error {
	nameIdx := c.pool.String(r.Name)
	condOff := uint32(len(c.code))

	// Parse and compile condition.
	var cond *jsonCondNode
	if err := json.Unmarshal([]byte(r.Condition), &cond); err != nil {
		return fmt.Errorf("parse condition: %w", err)
	}
	if err := c.compileNode(cond); err != nil {
		return fmt.Errorf("compile condition: %w", err)
	}
	c.code = Emit(c.code, OpRuleMatch, 0, 0)
	condLen := uint32(len(c.code)) - condOff

	// Parse and compile action.
	actionIdx := uint16(len(c.actions))
	var act *jsonActionNode
	if r.Action != "" {
		if err := json.Unmarshal([]byte(r.Action), &act); err != nil {
			return fmt.Errorf("parse action: %w", err)
		}
	}
	if err := c.compileActionJSON(act); err != nil {
		return fmt.Errorf("compile action: %w", err)
	}

	c.rules = append(c.rules, RuleHeader{
		NameIdx:      nameIdx,
		Priority:     int32(r.Priority),
		ConditionOff: condOff,
		ConditionLen: condLen,
		ActionIdx:    actionIdx,
	})

	return nil
}

func (c *jsonCompiler) compileNode(node *jsonCondNode) error {
	// Logical: {"OpLogic": "&&", "Conditions": [...]}
	if node != nil && node.OpLogic != nil {
		opLogic := *node.OpLogic
		if node.Conditions == nil {
			return fmt.Errorf("Conditions: expected array")
		}
		conditions := *node.Conditions
		for i, cond := range conditions {
			if cond == nil {
				return fmt.Errorf("Conditions[%d]: expected object", i)
			}
		}
		if opLogic == "not" && len(conditions) > 0 {
			if err := c.compileNode(conditions[0]); err != nil {
				return err
			}
			c.code = Emit(c.code, OpNot, 0, 0)
			return nil
		}
		jumpOp := OpJumpIfFalse
		logicOp := OpAnd
		if opLogic == "||" {
			jumpOp = OpJumpIfTrue
			logicOp = OpOr
		}
		for i, cond := range conditions {
			if err := c.compileNode(cond); err != nil {
				return err
			}
			if i < len(conditions)-1 {
				// Emit short-circuit jump, compile next condition, emit logic op, backpatch.
				jumpPos := len(c.code)
				c.code = Emit(c.code, jumpOp, 0, 0)

				if err := c.compileNode(conditions[i+1]); err != nil {
					return err
				}
				c.code = Emit(c.code, logicOp, 0, 0)
				dist := uint16(len(c.code) - jumpPos - InstrSize)
				c.code[jumpPos+2] = byte(dist)
				c.code[jumpPos+3] = byte(dist >> 8)

				// Chain remaining conditions.
				for j := i + 2; j < len(conditions); j++ {
					jumpPos2 := len(c.code)
					c.code = Emit(c.code, jumpOp, 0, 0)
					if err := c.compileNode(conditions[j]); err != nil {
						return err
					}
					c.code = Emit(c.code, logicOp, 0, 0)
					dist2 := uint16(len(c.code) - jumpPos2 - InstrSize)
					c.code[jumpPos2+2] = byte(dist2)
					c.code[jumpPos2+3] = byte(dist2 >> 8)
				}
				return nil
			}
		}
		return nil
	}

	if node != nil && node.ForeachOperator != nil {
		return c.compileForeach(node)
	}

	// Comparison/Collection/String: {"Operator": "==", "Lhs": {...}, "Rhs": {...}}
	if node != nil && node.Operator != nil {
		operator := *node.Operator
		if node.Lhs != nil {
			if err := c.compileValue(node.Lhs); err != nil {
				return err
			}
		}
		if node.Rhs != nil {
			if err := c.compileValue(node.Rhs); err != nil {
				return err
			}
		}
		c.emitOperator(operator)
		return nil
	}

	// MathExpr at top level.
	if node != nil && node.MathExpr != nil {
		return c.compileNode(node.MathExpr)
	}

	// Value node -- delegate.
	return c.compileValue(node)
}

func (c *jsonCompiler) compileValue(node *jsonValueNode) error {
	if node == nil {
		c.code = Emit(c.code, OpLoadNull, 0, 0)
		return nil
	}

	// Variable reference.
	if node.VarExpr != nil {
		idx := c.pool.String(*node.VarExpr)
		c.code = Emit(c.code, OpLoadVar, 0, idx)
		return nil
	}

	// Constant value.
	if constVal := node.Const; constVal != nil {
		if constVal.StrConst != nil {
			idx := c.pool.String(*constVal.StrConst)
			c.code = Emit(c.code, OpLoadStr, 0, idx)
		} else if constVal.NumConst != nil {
			idx := c.pool.Number(*constVal.NumConst)
			c.code = Emit(c.code, OpLoadNum, 0, idx)
		} else if constVal.BoolConst != nil {
			arg := uint16(0)
			if *constVal.BoolConst {
				arg = 1
			}
			c.code = Emit(c.code, OpLoadBool, 0, arg)
		} else {
			c.code = Emit(c.code, OpLoadNull, 0, 0)
		}
		return nil
	}

	// Constant list.
	if node.ConstList != nil {
		constList := *node.ConstList
		var items []intern.PoolValue
		if len(constList) > 0 {
			items = make([]intern.PoolValue, 0, len(constList))
		}
		for i, item := range constList {
			if item == nil {
				return fmt.Errorf("ConstList[%d]: expected object", i)
			}
			if item.StrConst != nil {
				items = append(items, intern.PoolValue{Typ: intern.TypeString, Str: c.pool.String(*item.StrConst)})
			} else if item.NumConst != nil {
				items = append(items, intern.PoolValue{Typ: intern.TypeNumber, Num: *item.NumConst})
			} else if item.BoolConst != nil {
				items = append(items, intern.PoolValue{Typ: intern.TypeBool, Bool: *item.BoolConst})
			}
		}
		idx, length := c.pool.List(items)
		// Encode as two instructions: first carries list index, second carries length.
		// VM recognises OpLoadNull with flags=TypeList as list-load.
		c.code = Emit(c.code, OpLoadNull, intern.TypeList, idx)
		c.code = Emit(c.code, OpLoadNull, 0xFF, length)
		return nil
	}

	// Math expression used as a value.
	if node.MathExpr != nil {
		return c.compileNode(node.MathExpr)
	}

	// Fallback: null.
	c.code = Emit(c.code, OpLoadNull, 0, 0)
	return nil
}

func (c *jsonCompiler) compileForeach(node *jsonCondNode) error {
	logic := node.ForeachLogic
	var flag uint8
	switch logic {
	case "||":
		flag = FlagAny
	case "!||":
		flag = FlagNone
	default:
		flag = FlagAll
	}

	if node.ForeachVar == nil || *node.ForeachVar == "" {
		return fmt.Errorf("ForeachVar: expected non-empty string")
	}
	varName := *node.ForeachVar

	if node.Lhs == nil {
		return fmt.Errorf("Lhs: expected object")
	}
	if err := c.compileValue(node.Lhs); err != nil {
		return err
	}

	varIdx := c.pool.String(varName)
	c.code = Emit(c.code, OpIterBegin, flag, varIdx)

	if node.Condition == nil {
		return fmt.Errorf("Condition: expected object")
	}
	bodyStart := len(c.code)
	if err := c.compileNode(node.Condition); err != nil {
		return err
	}
	bodyLen := uint16(len(c.code) - bodyStart)

	c.code = Emit(c.code, OpIterNext, flag, bodyLen)
	c.code = Emit(c.code, OpIterEnd, flag, 0)
	return nil
}

func (c *jsonCompiler) emitOperator(op string) {
	switch op {
	case "==":
		c.code = Emit(c.code, OpEq, 0, 0)
	case "!=":
		c.code = Emit(c.code, OpNeq, 0, 0)
	case ">":
		c.code = Emit(c.code, OpGt, 0, 0)
	case ">=":
		c.code = Emit(c.code, OpGte, 0, 0)
	case "<":
		c.code = Emit(c.code, OpLt, 0, 0)
	case "<=":
		c.code = Emit(c.code, OpLte, 0, 0)
	case "LIST_IN":
		c.code = Emit(c.code, OpIn, 0, 0)
	case "!LIST_IN":
		c.code = Emit(c.code, OpNotIn, 0, 0)
	case "LIST_CONTAINS":
		c.code = Emit(c.code, OpContains, 0, 0)
	case "!LIST_CONTAINS":
		c.code = Emit(c.code, OpNotContains, 0, 0)
	case "LIST_RETAIN":
		c.code = Emit(c.code, OpRetains, 0, 0)
	case "!LIST_RETAIN":
		c.code = Emit(c.code, OpNotRetains, 0, 0)
	case "LIST_VAGUE_CONTAINS":
		c.code = Emit(c.code, OpVagueContains, 0, 0)
	case "SUBSET_OF":
		c.code = Emit(c.code, OpSubsetOf, 0, 0)
	case "SUPERSET_OF":
		c.code = Emit(c.code, OpSupersetOf, 0, 0)
	case "STRING_START_WITH":
		c.code = Emit(c.code, OpStartsWith, 0, 0)
	case "STRING_END_WITH":
		c.code = Emit(c.code, OpEndsWith, 0, 0)
	case "CONTAIN_REGEXP":
		c.code = Emit(c.code, OpMatches, 0, 0)
	case "IS_NULL":
		c.code = Emit(c.code, OpIsNull, 0, 0)
	case "!IS_NULL":
		c.code = Emit(c.code, OpIsNotNull, 0, 0)
	case "BETWEEN_ALL_CLOSE":
		c.code = Emit(c.code, OpBetweenCC, 0, 0)
	case "BETWEEN_ALL_OPEN":
		c.code = Emit(c.code, OpBetweenOO, 0, 0)
	case "BETWEEN_LEFT_CLOSE_RIGHT_OPEN":
		c.code = Emit(c.code, OpBetweenCO, 0, 0)
	case "BETWEEN_LEFT_OPEN_RIGHT_CLOSE":
		c.code = Emit(c.code, OpBetweenOC, 0, 0)
	case "+":
		c.code = Emit(c.code, OpAdd, 0, 0)
	case "-":
		c.code = Emit(c.code, OpSub, 0, 0)
	case "*":
		c.code = Emit(c.code, OpMul, 0, 0)
	case "/":
		c.code = Emit(c.code, OpDiv, 0, 0)
	case "%":
		c.code = Emit(c.code, OpMod, 0, 0)
	}
}

func (c *jsonCompiler) compileActionJSON(act *jsonActionNode) error {
	if act == nil {
		c.actions = append(c.actions, ActionEntry{})
		return nil
	}
	name := ""
	if act.ActionName != nil {
		name = *act.ActionName
	}
	nameIdx := c.pool.String(name)
	var params []ActionParam

	if len(act.ParamMap) > 0 {
		params = make([]ActionParam, 0, len(act.ParamMap))
		for key, val := range act.ParamMap {
			keyIdx := c.pool.String(key)
			valOff := uint32(len(c.code))
			if val == nil {
				return fmt.Errorf("ParamMap.%s: expected object", key)
			}
			if err := c.compileValue(val); err != nil {
				return err
			}
			valLen := uint32(len(c.code)) - valOff
			params = append(params, ActionParam{KeyIdx: keyIdx, ValueOff: valOff, ValueLen: valLen})
		}
	}

	c.actions = append(c.actions, ActionEntry{NameIdx: nameIdx, Params: params})
	return nil
}
