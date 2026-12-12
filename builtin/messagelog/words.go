package messagelog

import "unicode"

// tokenize 把一段消息文本切成用于词频统计的 token。
//
// 规则（确定性、无外部依赖）：
//   - ASCII 字母/数字、下划线与单引号组成单词，统一转小写；
//   - 连续汉字（unicode.Han）按相邻两字切分为二字组（"你好世界" -> 你好、好世、世界）；
//   - 其他字符（空白、标点、假名、emoji 等）作为分隔符；
//   - 丢弃长度小于 2 的 token，并过滤内置中英文停用词。
//
// 这不是真正的中文分词：二字组会有交叉，但无需词典、结果稳定，并且可以
// 直接从历史文本重建。
func tokenize(text string) []string {
	if text == "" {
		return nil
	}
	var (
		tokens []string
		ascii  []rune
		han    []rune
	)
	flushASCII := func() {
		if len(ascii) >= 2 {
			word := string(ascii)
			if !isStopword(word) {
				tokens = append(tokens, word)
			}
		}
		ascii = ascii[:0]
	}
	flushHan := func() {
		for i := 0; i+1 < len(han); i++ {
			word := string(han[i : i+2])
			if !isStopword(word) {
				tokens = append(tokens, word)
			}
		}
		han = han[:0]
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			han = append(han, r)
		case isASCIIWordRune(r):
			flushHan()
			ascii = append(ascii, unicode.ToLower(r))
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()
	return tokens
}

// addWordCounts 把文本中的 token 累加到 counts。
func addWordCounts(counts map[string]int, text string) {
	for _, word := range tokenize(text) {
		counts[word]++
	}
}

func isASCIIWordRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '_', r == '\'':
		return true
	default:
		return false
	}
}

// isStopword 是内置的小型停用词表；规模很小，用 switch 避免可变包级状态。
func isStopword(word string) bool {
	switch word {
	case "the", "and", "for", "are", "but", "not", "you", "all", "can", "her", "was",
		"one", "our", "out", "his", "has", "had", "him", "she", "its", "who", "why",
		"how", "what", "when", "where", "which", "this", "that", "with", "from",
		"have", "will", "your", "they", "them", "then", "than", "there", "here",
		"into", "about", "just", "like", "some", "would", "could", "should":
		return true
	case "我们", "你们", "他们", "她们", "这个", "那个", "什么", "怎么", "就是",
		"没有", "不是", "可以", "因为", "所以", "但是", "然后", "一个", "现在",
		"还是", "已经", "如果", "真的", "这样", "那样", "自己", "知道", "觉得":
		return true
	default:
		return false
	}
}
