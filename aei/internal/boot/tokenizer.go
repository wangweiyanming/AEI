// Package boot：C03 分词器的**真实现**。
//
// 此前 `window.WithTokenizer(devTokenizer{})` 用的是估算口径（中文 1 字 1 token、
// 英文 4 字符 1 token）。估算的代价写在台账里：**偏大时窗口提前截断丢上下文，
// 偏小时多塞可能超模型上限**——两个方向都不报错，只是结果悄悄变差。
//
// 换掉它的最小诚实做法是：读一份**随模型发货的词表**，按 BPE 真合并一遍。
// 词表放在 `<data_dir>/tokenizers/tokenizer.json`，格式是 HuggingFace
// `tokenizer.json` 的 **BPE 子集**（`model.type` / `model.vocab` / `model.merges`）——
// 选它是刻意的：它是事实上的交换格式，`transformers` / `tokenizers` 都能导出，
// 部署方不需要为本仓另造一种词表。
//
// 三条边界写在代码里（都不假装支持）：
//
//  1. **只认 BPE。** `model.type` 不是 `BPE`（Unigram / WordPiece 等）⇒ 装配期
//     拒绝并点名。硬按 BPE 去跑一份 Unigram 词表，得到的数字看起来合理、
//     其实无意义——这比用估算更坏，因为估算至少写在台账里。
//  2. **词表与 merges 缺一不可。** 只有 vocab 没有 merges，BPE 退化成"按字符数"，
//     与估算同级却摘掉了台账行；这是"配了不生效"的另一种形状，一律拒绝。
//  3. **文件在就必须能用。** 读不出来 / JSON 坏 / 字段不合规一律**装配失败**，
//     不退回估算。退回估算等于让一份写错的配置安静生效（教训 2：
//     配了不生效比配不上更坏）。
//
// 已知与 HF 实现的偏离（写清，不藏）：预分词按 GPT-2 的字节级规则手写实现
// （可选一个前导空白 + 同类字符连续串 + 英文缩写后缀单列），**不读文件里的
// `pre_tokenizer` 字段**。对中文（逐字进 BPE）与英文（空白切词）是准的；
// 若某个模型用的是正则预分词的特例（例如把连续数字按 3 位分组的
// `tiktoken` 变体），会在此类文本上差几个 token。
package boot

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// tokenizerRel 共享词表相对数据目录的路径。
//
// 之前这是**唯一**的一条路径：C03 的 `Tokenizer` 端口全局一个，
// 于是「配两个模型、各带词表」时只有一份能落在这里，另一个模型按**别人的
// 词表**数 token——窗口提前截断或多塞，两边都不报错，只是结果悄悄变差。
//
// 现在它是**兼容位**：只有一个对话模型的部署照旧用它（存量安装不许因为
// 这次改动起不来）；模型专属的那一份在 `tokenizers/<模型 id>.json`，
// 由 `loadTokenizerFor` 按装配在用的模型挑。
const tokenizerRel = "tokenizers/tokenizer.json"

// bpeModelFile 是 `tokenizer.json` 里本实现读取的部分。
//
// `Merges` 用 RawMessage：HF 导出过两种形态——`"Ġ t"`（旧，空格分隔）
// 与 `["Ġ","t"]`（新，数组）。只认一种会让一半现成文件读不了，
// 而"读不了"在这里等于装配失败（不给静默降级）。
type bpeModelFile struct {
	Model struct {
		Type   string            `json:"type"`
		Vocab  map[string]int    `json:"vocab"`
		Merges []json.RawMessage `json:"merges"`
	} `json:"model"`
}

// bpeTokenizer 按 merges 的优先级做贪心合并。
type bpeTokenizer struct {
	// ranks 合并对 → 优先级（在 merges 里的序号，越小越先合）。
	ranks map[[2]string]int
}

// ContextTokenizer 返回 C03 **实际注入**的分词端口。
//
// 与台账互补：台账回答"这一处还是不是替身"，这一口回答"注入的到底是哪一份"。
// 两者都缺一不可——只判台账时，装配点把真实现读出来又扔掉（照样不登记）
// 这种错法一路绿。
func (s *System) ContextTokenizer() ctxm.Tokenizer {
	if s == nil || s.L2 == nil {
		return nil
	}
	return s.L2.tokenizer
}

// Count 返回真分词数。
func (t *bpeTokenizer) Count(text string) int {
	if text == "" {
		return 0
	}
	n := 0
	for _, pre := range pretokenize(text) {
		n += t.countPretoken(pre)
	}
	return n
}

// countPretoken 对一个预分词片段跑 BPE，返回合并到不能再合时的符号数。
//
// 逐轮取**优先级最高**（rank 最小）的相邻对并合并本轮全部出现——这是
// BPE 的定义。不做"只合一处"的简化：那会在重复片段上多算 token。
func (t *bpeTokenizer) countPretoken(pre string) int {
	if pre == "" {
		return 0
	}
	syms := make([]string, 0, len(pre))
	for i := 0; i < len(pre); i++ {
		syms = append(syms, string(byteRune()[pre[i]]))
	}
	for len(syms) > 1 {
		best, bestRank := -1, 0
		for i := 0; i+1 < len(syms); i++ {
			r, ok := t.ranks[[2]string{syms[i], syms[i+1]}]
			if !ok {
				continue
			}
			if best < 0 || r < bestRank {
				best, bestRank = i, r
			}
		}
		if best < 0 {
			break
		}
		merged := make([]string, 0, len(syms)-1)
		merged = append(merged, syms[:best]...)
		merged = append(merged, syms[best]+syms[best+1])
		for i := best + 2; i < len(syms); i++ {
			if i+1 < len(syms) && syms[i] == syms[best] && syms[i+1] == syms[best+1] {
				merged = append(merged, syms[i]+syms[i+1])
				i++
				continue
			}
			merged = append(merged, syms[i])
		}
		syms = merged
	}
	return len(syms)
}

// loadTokenizer 读**共享**的那一份词表（`<data_dir>/tokenizers/tokenizer.json`）。
//
// 三个返回值：分词器、**是否接了真词表**、错误。第二个值决定台账里那一行
// 在不在——"这一处现在还是不是替身"是装配期的事实，不该让读者去猜配置。
//
// 之后装配走 `loadTokenizerFor`（按模型选）；这个函数留作
// 「只认共享位」的那一层，判据与单模型路径都用它。
func loadTokenizer(dataDir string) (ctxm.Tokenizer, bool, error) {
	tok, found, err := readTokenizerFile(filepath.Join(dataDir, tokenizerRel))
	if err != nil {
		return nil, false, err
	}
	if !found {
		return devTokenizer{}, false, nil
	}
	return tok, true, nil
}

// readTokenizerFile 读一份词表文件；第三个返回值表示**文件在不在**。
//
// 文件在就必须能用（读不出 / JSON 坏 / 形状不合规一律报错），不在才交回
// 「没有」——这条边界与三条边界同一份，只是把「路径」变成参数。
func readTokenizerFile(path string) (ctxm.Tokenizer, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, true, aerrors.Wrap("BOOT-503-000",
			"分词词表读不出来（"+path+"）：文件在就必须能用，不退回估算", err)
	}
	var f bpeModelFile
	if jerr := json.Unmarshal(raw, &f); jerr != nil {
		return nil, true, aerrors.Wrap("BOOT-422-000",
			"分词词表不是合法 JSON（"+path+"）：修文件或删掉它回到估算，不要留一份坏配置在这", jerr)
	}
	typ := strings.TrimSpace(f.Model.Type)
	if typ != "BPE" {
		return nil, true, aerrors.New("BOOT-422-000",
			"分词词表的 model.type 是 "+quoteOrEmpty(typ)+"（"+path+"），本实现只认 BPE："+
				"Unigram / WordPiece 按 BPE 跑出来的数字看着合理其实无意义，不如回到估算")
	}
	if len(f.Model.Vocab) == 0 || len(f.Model.Merges) == 0 {
		return nil, true, aerrors.New("BOOT-422-000",
			"分词词表缺 model.vocab 或 model.merges（"+path+"）：只有词表没有合并表时，"+
				"BPE 退化成按字符数——与估算同级却摘掉了台账行，这是「配了不生效」")
	}
	rranks := make(map[[2]string]int, len(f.Model.Merges))
	for i, m := range f.Model.Merges {
		pair, perr := parseMerge(m)
		if perr != nil {
			return nil, true, aerrors.Wrap("BOOT-422-000",
				"分词词表第 "+strconv.Itoa(i)+" 条 merges 读不懂（"+path+"）", perr)
		}
		if _, ok := rranks[pair]; ok {
			// 先出现的那条优先：重复定义在 HF 的导出里偶有出现，
			// 据此覆写会让同一份文件在不同实现间给出不同数。
			continue
		}
		rranks[pair] = i
	}
	return &bpeTokenizer{ranks: rranks}, true, nil
}

// tokenizerRelFor 模型专属词表的相对路径。
//
// 模型 id 进文件名，所以要挡住路径穿越：`..` 与分隔符一律拒，而不是
// 悄悄清洗成别的名字——清洗的结果是「文件放对了却读不到」，那种错最难查。
func tokenizerRelFor(modelID string) (string, error) {
	id := strings.TrimSpace(modelID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return "", aerrors.New("BOOT-422-000",
			"模型 id "+quoteOrEmpty(id)+" 不能用作词表文件名（不能为空、不能含路径分隔符或 ..）："+
				"请改用字母、数字、点、下划线与连字符")
	}
	return filepath.ToSlash(filepath.Join("tokenizers", id+".json")), nil
}

// loadTokenizerFor 按**装配在用的那个模型**选词表。
//
// 三条规则，顺序就是优先级：
//
//  1. `tokenizers/<模型 id>.json` 在 → 用它。这是唯一不会错的形状：
//     每份词表跟着它自己的模型走。
//  2. 否则看共享的 `tokenizers/tokenizer.json`：
//     - 只有一个对话模型 → 用它（存量安装的兼容位，那份词表只可能是它的）；
//     - 有两个及以上 → **拒起**。此刻说不清这份词表是给谁的，用下去就是
//     「按别人的词表数 token」——正是本缺陷的形态。报文点名两种改法。
//  3. 都没有 → 回退估算，并在台账里如实登记（代价：偏大提前截断、偏小超限）。
//
// 第三个返回值是**实际用到的相对路径**（估算时为空），给台账那句话与日志用：
// 「读的是哪一份」是排障第一个要问的问题，不该让人去猜。
func loadTokenizerFor(dataDir, modelID string, chatModels int) (ctxm.Tokenizer, bool, string, error) {
	if id := strings.TrimSpace(modelID); id != "" {
		rel, err := tokenizerRelFor(id)
		if err != nil {
			return nil, false, "", err
		}
		tok, found, err := readTokenizerFile(filepath.Join(dataDir, rel))
		if err != nil {
			return nil, false, "", err
		}
		if found {
			return tok, true, rel, nil
		}
	}
	tok, found, err := readTokenizerFile(filepath.Join(dataDir, tokenizerRel))
	if err != nil {
		return nil, false, "", err
	}
	if !found {
		return devTokenizer{}, false, "", nil
	}
	if chatModels > 1 {
		own, perr := tokenizerRelFor(modelID)
		hint := "tokenizers/<模型 id>.json"
		if perr == nil {
			hint = own
		}
		return nil, false, "", aerrors.New("BOOT-422-000",
			"配了 "+strconv.Itoa(chatModels)+" 个对话模型，而词表只有共享的一份（"+tokenizerRel+"）："+
				"说不清这份词表是给谁的，按它数 token 只会是「别人的词表」。请把它复制/改名成"+
				"每模型一份（本机在用 "+quoteOrEmpty(modelID)+" → "+hint+"），"+
				"或删掉共享的那份回到估算")
	}
	return tok, true, tokenizerRel, nil
}

// parseMerge 解析一条 merge（旧形态 `"a b"` / 新形态 `["a","b"]`）。
func parseMerge(raw json.RawMessage) ([2]string, error) {
	var out [2]string
	s := strings.TrimSpace(string(raw))
	switch {
	case strings.HasPrefix(s, `"`):
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return out, err
		}
		// 词条本身可能含空格（映射后的空白字符是 `Ġ`，一般不含），
		// 因此只切**第一个**空格：切成两段，余下全归第二段。
		i := strings.IndexByte(str, ' ')
		if i < 0 {
			return out, errors.New("缺分隔空格：" + str)
		}
		return [2]string{str[:i], str[i+1:]}, nil
	case strings.HasPrefix(s, "["):
		var arr []string
		if err := json.Unmarshal(raw, &arr); err != nil {
			return out, err
		}
		if len(arr) != 2 {
			return out, errors.New("数组元素不是两个")
		}
		return [2]string{arr[0], arr[1]}, nil
	}
	return out, errors.New("既不是字符串也不是数组")
}

func quoteOrEmpty(s string) string {
	if s == "" {
		return "（空）"
	}
	return s
}

// ---------- 预分词（字节级，GPT-2 规则的手写版） ----------

// pretokenize 把文本切成 BPE 的作用单位。
//
// 规则（对应 GPT-2 的 ` ?\p{L}+` / ` ?\p{N}+` / ` ?[^\s\p{L}\p{N}]+` / 空白段）：
//   - 一段空白后面还有内容时，**最后一个空白字符**留给下一个片段作前缀，
//     其余空白自成一个片段（这就是 `\s+(?!\S)` 那条前瞻的实际效果）；
//   - 字母、数字、符号各自成串，不混串；
//   - 英文缩写后缀（`'s` / `'re` / `'ll` …）单独成片段。
func pretokenize(s string) []string {
	out := make([]string, 0, 8)
	i := 0
	for i < len(s) {
		r, _ := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			j := i
			for j < len(s) {
				r2, sz2 := utf8.DecodeRuneInString(s[j:])
				if !unicode.IsSpace(r2) {
					break
				}
				j += sz2
			}
			if j >= len(s) {
				out = append(out, s[i:j])
				i = j
				continue
			}
			last := lastRuneStart(s, i, j)
			if last > i {
				out = append(out, s[i:last])
			}
			tok, next := takeWord(s, last)
			out = append(out, tok)
			if suf, ok := contractionAt(s[next:]); ok {
				out = append(out, suf)
				next += len(suf)
			}
			i = next
			continue
		}
		tok, next := takeWord(s, i)
		out = append(out, tok)
		if suf, ok := contractionAt(s[next:]); ok {
			out = append(out, suf)
			next += len(suf)
		}
		i = next
	}
	return out
}

// takeWord 从 i 取一个片段：可选的**一个**前导空白 + 同类字符连续串。
//
// 前导空白不是可选项：GPT-2 的 `?\p{L}+` 把空格归给**后面**那个词
// （词表里的 `Ġword` 就是一整个 token）。少了这一步，`a b` 会被切成
// `a` / `Ġ` / `b` 三段，凭空多出一个 token。
func takeWord(s string, i int) (string, int) {
	start := i
	if i < len(s) {
		if r, sz := utf8.DecodeRuneInString(s[i:]); unicode.IsSpace(r) {
			i += sz
		}
	}
	if i >= len(s) {
		return s[start:i], i
	}
	r, sz := utf8.DecodeRuneInString(s[i:])
	i += sz
	var pred func(rune) bool
	switch {
	case unicode.IsLetter(r):
		pred = unicode.IsLetter
	case unicode.IsNumber(r):
		pred = unicode.IsNumber
	default:
		pred = func(c rune) bool {
			return !unicode.IsSpace(c) && !unicode.IsLetter(c) && !unicode.IsNumber(c)
		}
	}
	for i < len(s) {
		r2, sz2 := utf8.DecodeRuneInString(s[i:])
		if !pred(r2) {
			break
		}
		i += sz2
	}
	return s[start:i], i
}

// contractionAt 识别英文缩写后缀（`'s` / `'t` / `'re` / `'ve` / `'m` / `'ll` / `'d`）。
func contractionAt(s string) (string, bool) {
	if len(s) < 2 || s[0] != '\'' {
		return "", false
	}
	for _, suf := range []string{"re", "ve", "ll", "s", "t", "m", "d"} {
		if strings.HasPrefix(s[1:], suf) {
			return "'" + suf, true
		}
	}
	return "", false
}

// lastRuneStart 返回 [i,j) 里最后一个 rune 的起始字节位。
func lastRuneStart(s string, i, j int) int {
	k := i
	last := i
	for k < j {
		last = k
		_, sz := utf8.DecodeRuneInString(s[k:])
		k += sz
	}
	return last
}

// ---------- 字节级映射（bytes_to_unicode） ----------

// byteRune 是 GPT-2 的字节→可打印字符映射：可打印拉丁字符原样通过，
// 其余（控制符、空白、非 ASCII 字节）映射到 256 以上的码位。
//
// 为什么必须做这层：词表里的 `Ġ` 就是空格、`Ċ` 就是换行。不做映射，
// 同一段文本按字节查词表会全部落空，BPE 退化成"每字节一个 token"——
// 又是一份"看起来在算"的假数字。
var byteRune = sync.OnceValue(buildByteRune)

func buildByteRune() [256]rune {
	var bs, cs []int
	for i := int('!'); i <= int('~'); i++ {
		bs = append(bs, i)
	}
	for i := 0xA1; i <= 0xAC; i++ {
		bs = append(bs, i)
	}
	for i := 0xAE; i <= 0xFF; i++ {
		bs = append(bs, i)
	}
	cs = append(cs, bs...)
	n := 0
	for b := 0; b < 256; b++ {
		seen := false
		for _, x := range bs {
			if x == b {
				seen = true
				break
			}
		}
		if seen {
			continue
		}
		bs = append(bs, b)
		cs = append(cs, 256+n)
		n++
	}
	var out [256]rune
	for i, b := range bs {
		out[b] = rune(cs[i])
	}
	return out
}
