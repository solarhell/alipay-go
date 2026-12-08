// Command postgen 对 oapi-codegen 的产物做两步加工。
//
// 一、抹平错误码。oapi-codegen 按接口各生成一套错误码类型
// （AlipayTradeCloseErrorResponseModelCode、AlipayTradeQueryErrorResponseModelCode ...），
// 于是同一个 "ACQ.SYSTEM_ERROR" 在六个接口里是六个互不相等的常量，调用方
// 写不出 `if err.Code == alipay.CodeACQSystemError` 这种最基本的判断。本工具
// 把它们抹平成一个全局 Code 类型，值仍是支付宝官方原码，一个字都没改。
//
// 二、剪掉死代码，见 prune.go。
//
// 之所以解析已生成的 Go 代码而不是直接解析 3.6MB 的 YAML：错误码集合天然
// 跟着 scripts/operations.txt 的白名单走——白名单加一个接口，重跑 make generate，
// 它的错误码自动进来，两处不会走散。而且只用标准库，不给 SDK 添依赖。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
)

func main() {
	log.SetFlags(0)
	in := flag.String("in", "internal/openapi/openapi.gen.go", "生成的 OpenAPI 源文件")
	out := flag.String("out", "code_gen.go", "错误码输出文件")
	pkg := flag.String("package", "alipay", "错误码输出文件的包名")
	flag.Parse()

	src, err := os.ReadFile(*in)
	if err != nil {
		log.Fatalf("读取 %s: %v", *in, err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, *in, src, parser.ParseComments)
	if err != nil {
		log.Fatalf("解析 %s: %v", *in, err)
	}

	codes := extractCodes(f)
	if len(codes) == 0 {
		log.Fatalf("在 %s 中没有找到任何错误码，生成器的假设可能已经失效", *in)
	}
	gen, err := render(*pkg, *in, codes)
	if err != nil {
		log.Fatalf("生成错误码: %v", err)
	}
	if writeErr := writeFile(*out, gen); writeErr != nil {
		log.Fatalf("写入 %s: %v", *out, writeErr)
	}
	fmt.Printf("    %d 个错误码 -> %s\n", len(codes), *out)

	pruned, removed, err := prune(f, fset, src)
	if err != nil {
		log.Fatalf("剪枝: %v", err)
	}
	if writeErr := writeFile(*in, pruned); writeErr != nil {
		log.Fatalf("写入 %s: %v", *in, writeErr)
	}
	fmt.Printf("    剪掉 %d 个未使用的 DefaultResponse 类型\n", removed)
}

// extractCodes 收集所有 *ErrorResponseModelCode 类型常量的字面值并去重。
func extractCodes(f *ast.File) []string {
	seen := map[string]bool{}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			if vs, isValue := spec.(*ast.ValueSpec); isValue && isCodeType(vs.Type) {
				for _, s := range stringValues(vs) {
					seen[s] = true
				}
			}
		}
	}

	codes := make([]string, 0, len(seen))
	for c := range seen {
		codes = append(codes, splitCompoundCode(c)...)
	}
	sort.Strings(codes)
	return dedupe(codes)
}

// isCodeType 报告常量的类型是否为错误码枚举。
//
// 两类枚举：各接口自己的 <Op>ErrorResponseModelCode（业务码），以及每个接口
// default 响应都引用的 CommonErrorTypeCode（网关公共码：限流、签名、鉴权、
// 网关未知错误……）。后者曾被漏掉——2026-09-07 才发现限流码 app-call-limited /
// method-call-limited 就在这张表里，而此前的实测与检索都没找到它。
func isCodeType(typ ast.Expr) bool {
	ident, ok := typ.(*ast.Ident)
	return ok && (strings.HasSuffix(ident.Name, "ErrorResponseModelCode") || ident.Name == "CommonErrorTypeCode")
}

// stringValues 取出常量声明里的字符串字面值。
func stringValues(vs *ast.ValueSpec) []string {
	var out []string
	for _, v := range vs.Values {
		lit, ok := v.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			continue
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			continue
		}
		out = append(out, s)
	}
	return out
}

// splitCompoundCode 把规范里被塞成一条的多个错误码拆开。
//
// CommonErrorType 里有一条枚举值是 "app-key-security-risk, app-cert-expired"——
// 显然是两个码被逗号连在了一起写进了规范。原样生成出来的常量永远匹配不到真实
// 报文（网关只会返回其中之一），拆成两个各自独立的码才有用。
func splitCompoundCode(code string) []string {
	if !strings.Contains(code, ",") {
		return []string{code}
	}
	var out []string
	for part := range strings.SplitSeq(code, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func dedupe(sorted []string) []string {
	out := sorted[:0]
	for i, c := range sorted {
		if i == 0 || c != sorted[i-1] {
			out = append(out, c)
		}
	}
	return out
}

// knownMismatches 记录规范枚举值与线上实际返回不一致的错误码。
//
// 支付宝这份 OpenAPI 规范是官方维护的，但账单域的错误码枚举与网关实际返回对
// 不上——照着常量判断会漏判。这里把实测结论直接写进生成的代码，让拿到常量的
// 人当场看见，而不是等线上出了问题再去翻文档。
//
// 发现新的不一致就往这里加一行，重跑 make generate 即可。
func knownMismatches() map[string]string {
	return map[string]string{
		"BILL_NOT_EXIST":     `线上实际返回 "isp.bill_not_exist"，本常量匹配不到（2026-09-04 生产商户账号实测）`,
		"INVAILID_ARGUMENTS": `线上实际返回 "invalid_arguments"，本常量匹配不到（2026-09-04 生产商户账号实测）`,
	}
}

// initialisms 保持全大写的词。ACQ 是支付宝收单域的官方前缀，留着方便和
// 官方文档对照；其余是 Go 惯例中的首字母缩略词。
func initialisms() map[string]string {
	return map[string]string{
		"ACQ": "ACQ", "ID": "ID", "IP": "IP", "ISV": "ISV", "PC": "PC", "URL": "URL",
	}
}

// constName 把官方错误码转成 Go 常量名，不做任何语义改写。
//
//	ACQ.TRADE_NOT_EXIST -> CodeACQTradeNotExist
//	TRADE_NOT_EXIST     -> CodeTradeNotExist
//	app-call-limited    -> CodeAppCallLimited   （公共码是小写连字符风格）
//
// 这两个码在 spec 里同时存在（后者来自账单下载接口），所以域前缀必须保留，
// 否则会撞名——也正因如此，常量名一律与原码一一对应，不合并、不简写。
func constName(code string) string {
	keep := initialisms()
	var b strings.Builder
	b.WriteString("Code")
	for _, word := range strings.FieldsFunc(code, func(r rune) bool { return r == '.' || r == '_' || r == '-' }) {
		if up, ok := keep[word]; ok {
			b.WriteString(up)
			continue
		}
		b.WriteString(strings.ToUpper(word[:1]) + strings.ToLower(word[1:]))
	}
	return b.String()
}

func render(pkg, src string, codes []string) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, `// Code generated by internal/cmd/postgen from %s. DO NOT EDIT.
// 重新生成：make generate

package %s

// Code 是支付宝返回的业务错误码。
//
// 常量取自官方 OpenAPI 规范中各接口 ErrorResponseModel 的 code 枚举，值即
// 官方原码；未收录的码同样会被解析出来，直接比较字符串即可，不必等 SDK 更新。
//
// 注意：规范里的枚举值并非全部与线上一致。账单域已确认有出入，相关常量下方
// 标注了实测结论。交易域（ACQ.*）目前未发现不一致。做资金相关判断前，建议对
// 着真实环境验证一次错误码，不要只依赖本文件。
//
// 常量分两类：各接口自己的业务码（如 ACQ.TRADE_NOT_EXIST，大写下划线），以及每个
// 接口的 default 响应都会返回的网关公共码（如 app-call-limited，小写连字符）。
// 公共码的写法已由线上验证：未签名请求返回的 missing-timestamp 就在这张表里。
//
// 限流码有两层。业务码 SYSTEM_RATE_LIMIT 有线上样本：2026-09-07 对生产网关的账单
// 下载地址查询压到约 2000 rps 时返回 HTTP 400、message「系统流量超限」，规范原样
// ——系统级流控。公共码 app-call-limited / method-call-limited（应用级 / 接口级配额）
// 尚无线上样本；交易查询压到 800 rps 也未触发。两层都在 Retryable 的表里。
//
// unknow-error 有样本：HTTP 500、message「系统繁忙」（2026-09-07 沙箱过载时观测，
// 生产网关未见），这是网关过载的呈现而非限流码，判为结果未知。
type Code string

// 错误码常量，按官方原码字典序排列。
const (
`, src, pkg)

	names := make(map[string]string, len(codes))
	for _, c := range codes {
		n := constName(c)
		if prev, dup := names[n]; dup {
			return nil, fmt.Errorf("常量名冲突：%q 与 %q 都映射到 %s", prev, c, n)
		}
		names[n] = c
	}

	width := 0
	for n := range names {
		if len(n) > width {
			width = len(n)
		}
	}
	mismatches := knownMismatches()
	for _, c := range codes {
		if note, ok := mismatches[c]; ok {
			fmt.Fprintf(&b, "\n\t// %s\n", note)
			fmt.Fprintf(&b, "\t%s Code = %q\n\n", constName(c), c)
			continue
		}
		fmt.Fprintf(&b, "\t%-*s Code = %q\n", width, constName(c), c)
	}
	b.WriteString(")\n")
	return b.Bytes(), nil
}
