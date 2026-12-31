package ai

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// tokenize 把文本切成检索 token。
//
// 规则与 messagelog 的词频统计保持一致：ASCII/Unicode 字母数字词按空白与
// 标点切分并转小写；连续汉字按相邻二字组切分。单字查询保留该字，避免
// “猫”这类短查询没有 token。不做词形还原，也不引入中文分词词典。
func tokenize(text string) []string {
	var (
		out  []string
		word strings.Builder
		cjk  []rune
	)
	flushWord := func() {
		if word.Len() > 0 {
			out = append(out, word.String())
			word.Reset()
		}
	}
	flushCJK := func() {
		switch len(cjk) {
		case 0:
			return
		case 1:
			out = append(out, string(cjk[0]))
		default:
			for i := 0; i+1 < len(cjk); i++ {
				out = append(out, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case isCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			flushCJK()
			word.WriteRune(r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

// scanLowerTokens 按 tokenize 的规则遍历已小写文本的 token，并把每个
// token 作为 lower 的子串传给 emit，避免为未匹配的文档 token 分配字符串。
func scanLowerTokens(lower string, emit func(token string)) {
	var (
		wordStart                = -1
		wordEnd                  = -1
		cjkPrevStart, cjkPrevEnd = -1, -1
		cjkCount                 int
	)
	flushWord := func() {
		if wordStart >= 0 {
			emit(lower[wordStart:wordEnd])
			wordStart, wordEnd = -1, -1
		}
	}
	flushCJK := func() {
		if cjkCount == 1 {
			emit(lower[cjkPrevStart:cjkPrevEnd])
		}
		cjkCount = 0
		cjkPrevStart, cjkPrevEnd = -1, -1
	}
	for i := 0; i < len(lower); {
		r, size := utf8.DecodeRuneInString(lower[i:])
		end := i + size
		switch {
		case isCJK(r):
			flushWord()
			if cjkCount == 0 {
				cjkCount = 1
			} else {
				// 连续汉字按相邻二字组切分；每遇到下一个字即可输出上一对。
				emit(lower[cjkPrevStart:end])
				cjkCount++
			}
			cjkPrevStart, cjkPrevEnd = i, end
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			flushCJK()
			if wordStart < 0 {
				wordStart = i
			}
			wordEnd = end
		default:
			flushWord()
			flushCJK()
		}
		i = end
	}
	flushWord()
	flushCJK()
}

// uniqueTokens 去重并保留首次出现顺序。
func uniqueTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		out = append(out, token)
	}
	return out
}

func isCJK(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF, // CJK 统一表意文字
		r >= 0x3400 && r <= 0x4DBF, // 扩展 A
		r >= 0xF900 && r <= 0xFAFF, // 兼容表意文字
		r >= 0x3040 && r <= 0x30FF, // 日文假名
		r >= 0xAC00 && r <= 0xD7AF: // 韩文音节
		return true
	default:
		return false
	}
}
