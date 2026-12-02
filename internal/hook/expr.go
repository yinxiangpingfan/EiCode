// expr.go 规则的条件表达式(`if`):字段 == != =~ ~= 字面量,用 && || 与括号组合,
// && 优先于 ||。加载时解析成求值树并按事件的字段目录校验;正则预编译。
package hook

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"eicode/internal/perm"
)

// Context 一次事件触发的上下文;字段路径 a.b.c 对应嵌套 map 的键。
type Context map[string]any

// lookup 按路径取值;任一层不存在返回 nil。
func lookup(c Context, path string) any {
	var cur any = map[string]any(c)
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		if cur, ok = m[seg]; !ok {
			return nil
		}
	}
	return cur
}

// ────────────────────────────── 词法 ──────────────────────────────

type tokKind int

const (
	tokEOF tokKind = iota
	tokIdent
	tokString
	tokNumber
	tokRegex
	tokBool
	tokOp
	tokLParen
	tokRParen
)

type token struct {
	kind tokKind
	text string
	pos  int
}

type lexer struct {
	src string
	pos int
}

func (l *lexer) next() (token, error) {
	for l.pos < len(l.src) && unicode.IsSpace(rune(l.src[l.pos])) {
		l.pos++
	}
	if l.pos >= len(l.src) {
		return token{kind: tokEOF, pos: l.pos}, nil
	}
	start := l.pos
	ch := l.src[l.pos]
	switch {
	case ch == '(':
		l.pos++
		return token{kind: tokLParen, text: "(", pos: start}, nil
	case ch == ')':
		l.pos++
		return token{kind: tokRParen, text: ")", pos: start}, nil
	case ch == '"' || ch == '\'':
		return l.lexString(ch)
	case ch == '/':
		return l.lexRegex()
	case ch == '=' || ch == '!' || ch == '~' || ch == '&' || ch == '|':
		if l.pos+1 >= len(l.src) {
			return token{}, fmt.Errorf("位置 %d: 不完整的运算符 %q", start, string(ch))
		}
		two := l.src[l.pos : l.pos+2]
		switch two {
		case "==", "!=", "=~", "~=", "&&", "||":
			l.pos += 2
			return token{kind: tokOp, text: two, pos: start}, nil
		}
		return token{}, fmt.Errorf("位置 %d: 无法识别的运算符(从 %q 开始)", start, two)
	case ch == '-' || (ch >= '0' && ch <= '9'):
		return l.lexNumber()
	case isIdentStart(rune(ch)):
		return l.lexIdent()
	}
	return token{}, fmt.Errorf("位置 %d: 意外字符 %q", start, string(ch))
}

func (l *lexer) lexString(quote byte) (token, error) {
	start := l.pos
	l.pos++
	var b strings.Builder
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		switch ch {
		case quote:
			l.pos++
			return token{kind: tokString, text: b.String(), pos: start}, nil
		case '\\':
			if l.pos+1 >= len(l.src) {
				return token{}, fmt.Errorf("位置 %d: 字符串字面量没有结束", start)
			}
			l.pos++
			switch l.src[l.pos] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '\\':
				b.WriteByte('\\')
			case '"':
				b.WriteByte('"')
			case '\'':
				b.WriteByte('\'')
			default:
				return token{}, fmt.Errorf("位置 %d: 字符串里无法识别的转义 \\%c", l.pos-1, l.src[l.pos])
			}
			l.pos++
		case '\n':
			return token{}, fmt.Errorf("位置 %d: 字符串字面量不能跨行", start)
		default:
			b.WriteByte(ch)
			l.pos++
		}
	}
	return token{}, fmt.Errorf("位置 %d: 字符串字面量没有结束", start)
}

func (l *lexer) lexRegex() (token, error) {
	start := l.pos
	l.pos++
	var b strings.Builder
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		switch ch {
		case '/':
			l.pos++
			return token{kind: tokRegex, text: b.String(), pos: start}, nil
		case '\\':
			if l.pos+1 >= len(l.src) {
				return token{}, fmt.Errorf("位置 %d: 正则字面量没有结束", start)
			}
			if l.src[l.pos+1] == '/' {
				b.WriteByte('/')
			} else {
				b.WriteByte('\\')
				b.WriteByte(l.src[l.pos+1])
			}
			l.pos += 2
		case '\n':
			return token{}, fmt.Errorf("位置 %d: 正则字面量不能跨行", start)
		default:
			b.WriteByte(ch)
			l.pos++
		}
	}
	return token{}, fmt.Errorf("位置 %d: 正则字面量没有结束", start)
}

func (l *lexer) lexNumber() (token, error) {
	start := l.pos
	if l.src[l.pos] == '-' {
		l.pos++
	}
	digits := false
	for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
		digits = true
		l.pos++
	}
	if l.pos < len(l.src) && l.src[l.pos] == '.' {
		l.pos++
		frac := false
		for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
			frac = true
			l.pos++
		}
		if !frac {
			return token{}, fmt.Errorf("位置 %d: 小数点后面没有数字", start)
		}
	}
	if !digits {
		return token{}, fmt.Errorf("位置 %d: 数字字面量没有数字", start)
	}
	return token{kind: tokNumber, text: l.src[start:l.pos], pos: start}, nil
}

func isIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isIdentPart(r rune) bool {
	return r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// lexIdent 读一个字段路径:a、a.b、tool_input.command;true/false 是布尔字面量。
func (l *lexer) lexIdent() (token, error) {
	start := l.pos
	for l.pos < len(l.src) {
		r, size := utf8.DecodeRuneInString(l.src[l.pos:])
		if size == 0 || !isIdentPart(r) {
			break
		}
		l.pos += size
		if l.pos < len(l.src) && l.src[l.pos] == '.' {
			next, _ := utf8.DecodeRuneInString(l.src[l.pos+1:])
			if l.pos+1 >= len(l.src) || !isIdentStart(next) {
				return token{}, fmt.Errorf("位置 %d: 字段路径的 . 后面必须是字段名", l.pos)
			}
			l.pos++
		}
	}
	text := l.src[start:l.pos]
	if text == "true" || text == "false" {
		return token{kind: tokBool, text: text, pos: start}, nil
	}
	return token{kind: tokIdent, text: text, pos: start}, nil
}

// ────────────────────────────── 语法树与求值 ──────────────────────────────

type exprNode interface {
	eval(c Context) bool
	cmps() []*cmpNode
}

type orNode struct{ l, r exprNode }
type andNode struct{ l, r exprNode }

func (n *orNode) eval(c Context) bool  { return n.l.eval(c) || n.r.eval(c) }
func (n *andNode) eval(c Context) bool { return n.l.eval(c) && n.r.eval(c) }
func (n *orNode) cmps() []*cmpNode     { return append(n.l.cmps(), n.r.cmps()...) }
func (n *andNode) cmps() []*cmpNode    { return append(n.l.cmps(), n.r.cmps()...) }

type litKind int

const (
	litString litKind = iota
	litNumber
	litBool
)

type literal struct {
	kind litKind
	s    string
	b    bool
	num  *big.Rat
}

// cmpNode 一个比较:字段 op 字面量。=~ 的正则与 ~= 的 glob 在加载时准备好。
type cmpNode struct {
	field string
	op    string
	lit   literal
	re    *regexp.Regexp
}

func (n *cmpNode) eval(c Context) bool {
	v := lookup(c, n.field)
	switch n.op {
	case "=~":
		s, ok := v.(string)
		return ok && n.re != nil && n.re.MatchString(s)
	case "~=":
		s, ok := v.(string)
		return ok && perm.GlobMatch(n.lit.s, s)
	}
	// 字段缺失或类型不符时 == 与 != 都为假:!= 只对有效的比较结果取反。
	eq, ok := n.equals(v)
	if n.op == "!=" {
		return ok && !eq
	}
	return ok && eq
}

// equals 中的 ok 表示字段值可以参与这次比较。
func (n *cmpNode) equals(v any) (eq, ok bool) {
	switch n.lit.kind {
	case litString:
		s, ok := v.(string)
		return s == n.lit.s, ok
	case litBool:
		b, ok := v.(bool)
		return b == n.lit.b, ok
	}
	val := numberValue(v)
	return val != nil && val.Cmp(n.lit.num) == 0, val != nil
}

func numberValue(v any) *big.Rat {
	r := new(big.Rat)
	switch x := v.(type) {
	case int:
		return r.SetInt64(int64(x))
	case int8:
		return r.SetInt64(int64(x))
	case int16:
		return r.SetInt64(int64(x))
	case int32:
		return r.SetInt64(int64(x))
	case int64:
		return r.SetInt64(x)
	case uint:
		return r.SetUint64(uint64(x))
	case uint8:
		return r.SetUint64(uint64(x))
	case uint16:
		return r.SetUint64(uint64(x))
	case uint32:
		return r.SetUint64(uint64(x))
	case uint64:
		return r.SetUint64(x)
	case float32:
		return decimalFloat(float64(x), 32)
	case float64:
		return decimalFloat(x, 64)
	case json.Number:
		return jsonNumberValue(x)
	}
	return nil
}

func decimalFloat(value float64, bits int) *big.Rat {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(value, 'f', -1, bits))
	return r
}

func jsonNumberValue(value json.Number) *big.Rat {
	text := value.String()
	if text == "" || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) ||
		strings.TrimSpace(text) != text || !json.Valid([]byte(text)) {
		return nil
	}

	mantissa, exponentText, hasExponent := strings.Cut(strings.ToLower(text), "e")
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := whole + fraction
	significant := strings.Trim(digits, "0")
	if significant == "" {
		return new(big.Rat)
	}

	// Bound the normalized exponent. Zeros already present in the mantissa
	// can cancel a large written exponent without increasing the expansion.
	exponent := 0
	if hasExponent {
		var err error
		exponent, err = strconv.Atoi(exponentText)
		if err != nil {
			return nil
		}
	}
	leadingZeros := len(digits) - len(strings.TrimLeft(digits, "0"))
	offset := len(whole) - leadingZeros - 1
	const maxExponent = 324
	if exponent < -maxExponent-offset || exponent > maxExponent-offset {
		return nil
	}
	normalized := significant[:1]
	if len(significant) > 1 {
		normalized += "." + significant[1:]
	}
	if negative {
		normalized = "-" + normalized
	}
	normalized += "e" + strconv.Itoa(exponent+offset)
	if _, err := strconv.ParseFloat(normalized, 64); err != nil {
		return nil
	}
	r, _ := new(big.Rat).SetString(normalized)
	return r
}

func (n *cmpNode) cmps() []*cmpNode { return []*cmpNode{n} }

// ────────────────────────────── 解析 ──────────────────────────────

type parser struct {
	lx   *lexer
	peek *token
}

func (p *parser) next() (token, error) {
	if p.peek != nil {
		t := *p.peek
		p.peek = nil
		return t, nil
	}
	return p.lx.next()
}

func (p *parser) expect(kind tokKind, text string) (token, error) {
	t, err := p.next()
	if err != nil {
		return t, err
	}
	if t.kind != kind || (text != "" && t.text != text) {
		return t, fmt.Errorf("位置 %d: 期望 %s,得到 %q", t.pos, text, t.text)
	}
	return t, nil
}

// parseExpr 解析一条 if 表达式;空串表示无条件(返回 nil)。
func parseExpr(src string) (exprNode, error) {
	if strings.TrimSpace(src) == "" {
		return nil, nil
	}
	p := &parser{lx: &lexer{src: src}}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	t, err := p.next()
	if err != nil {
		return nil, err
	}
	if t.kind != tokEOF {
		return nil, fmt.Errorf("位置 %d: 多出的 %q", t.pos, t.text)
	}
	return n, nil
}

// parseOr: and ( '||' and )* —— && 优先于 ||。
func (p *parser) parseOr() (exprNode, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for {
		t, err := p.next()
		if err != nil {
			return nil, err
		}
		if t.kind != tokOp || t.text != "||" {
			p.peek = &t
			return l, nil
		}
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &orNode{l: l, r: r}
	}
}

func (p *parser) parseAnd() (exprNode, error) {
	l, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		t, err := p.next()
		if err != nil {
			return nil, err
		}
		if t.kind != tokOp || t.text != "&&" {
			p.peek = &t
			return l, nil
		}
		r, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		l = &andNode{l: l, r: r}
	}
}

func (p *parser) parsePrimary() (exprNode, error) {
	t, err := p.next()
	if err != nil {
		return nil, err
	}
	if t.kind == tokLParen {
		n, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokRParen, ")"); err != nil {
			return nil, err
		}
		return n, nil
	}
	if t.kind != tokIdent {
		return nil, fmt.Errorf("位置 %d: 期望字段名,得到 %q", t.pos, t.text)
	}
	op, err := p.next()
	if err != nil {
		return nil, err
	}
	if op.kind != tokOp || op.text == "&&" || op.text == "||" {
		return nil, fmt.Errorf("位置 %d: 字段 %s 后面期望比较操作符(== != =~ ~=),得到 %q", op.pos, t.text, op.text)
	}
	node := &cmpNode{field: t.text, op: op.text}
	lit, err := p.next()
	if err != nil {
		return nil, err
	}
	switch {
	case op.text == "=~" && (lit.kind == tokRegex || lit.kind == tokString):
		re, err := regexp.Compile(lit.text)
		if err != nil {
			return nil, fmt.Errorf("位置 %d: 正则无法编译: %v", lit.pos, err)
		}
		node.re, node.lit = re, literal{kind: litString, s: lit.text}
	case op.text == "~=" && lit.kind == tokString:
		node.lit = literal{kind: litString, s: lit.text}
	case (op.text == "==" || op.text == "!=") && lit.kind == tokString:
		node.lit = literal{kind: litString, s: lit.text}
	case (op.text == "==" || op.text == "!=") && lit.kind == tokNumber:
		l, err := numberLiteral(lit.text)
		if err != nil {
			return nil, fmt.Errorf("位置 %d: %v", lit.pos, err)
		}
		node.lit = l
	case (op.text == "==" || op.text == "!=") && lit.kind == tokBool:
		node.lit = literal{kind: litBool, b: lit.text == "true"}
	default:
		return nil, fmt.Errorf("位置 %d: 操作符 %s 后面的字面量类型不对(得到 %q)", lit.pos, op.text, lit.text)
	}
	return node, nil
}

func numberLiteral(text string) (literal, error) {
	if !strings.Contains(text, ".") {
		i, ok := new(big.Int).SetString(text, 10)
		if !ok || (!i.IsInt64() && !i.IsUint64()) {
			return literal{}, fmt.Errorf("数字字面量 %q 超出整数范围", text)
		}
		return literal{kind: litNumber, num: new(big.Rat).SetInt(i)}, nil
	}
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		return literal{}, fmt.Errorf("数字字面量 %q 无效", text)
	}
	return literal{kind: litNumber, num: r}, nil
}

// compileExpr 解析并按事件校验:字段须存在且是标量,=~ 与 ~= 只用于字符串。
func compileExpr(src string, ev Event) (exprNode, error) {
	n, err := parseExpr(src)
	if err != nil {
		return nil, fmt.Errorf("if 表达式无效: %v", err)
	}
	if n == nil {
		return nil, nil
	}
	for _, c := range n.cmps() {
		t, ok := fieldOf(ev, c.field)
		if !ok {
			return nil, fmt.Errorf("事件 %s 没有字段 %q", ev, c.field)
		}
		if t == fObject || t == fArray {
			return nil, fmt.Errorf("字段 %q 是%s,条件只能引用标量字段(可写 %s.<子字段>)", c.field, t, c.field)
		}
		if (c.op == "=~" || c.op == "~=") && t != fString && t != fAny {
			return nil, fmt.Errorf("操作符 %s 只用于字符串字段,%q 是%s", c.op, c.field, t)
		}
		if c.op == "==" || c.op == "!=" {
			if !literalMatches(t, c.lit.kind) {
				return nil, fmt.Errorf("字段 %q 是%s,不能与%s字面量比较", c.field, t, c.lit.kind)
			}
		}
	}
	return n, nil
}

// literalMatches 字段类型与 ==/!= 右值字面量是否同类;fAny 在运行时按实际值比较。
func literalMatches(t fieldType, k litKind) bool {
	switch t {
	case fString:
		return k == litString
	case fNumber:
		return k == litNumber
	case fBool:
		return k == litBool
	}
	return true
}

func (k litKind) String() string {
	switch k {
	case litString:
		return "字符串"
	case litNumber:
		return "数字"
	}
	return "布尔"
}
