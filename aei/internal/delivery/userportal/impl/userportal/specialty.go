package userportal

// 以 Agent 为中心的两件事：
//  1. 把 Agent 与经验归属域稳定绑定（改名、重启都不丢归属）；
//  2. 根据 Agent 名下经验自动归纳专业范围标签（大模型优先、关键词兜底）。
//
// 这里只做本站投影与编排：Agent 本体仍由 C31 判归属，经验正文仍由 C08/C25 读。
// 标签归纳是软动作——任何失败都只降级，绝不推翻已经成功的经验归档或规则固化。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/delivery/userportal/contract"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

const (
	maxSpecialtyMaterials = 12
	maxSpecialtyChars     = 3000
	maxSpecialtyTags      = 4
	// keywordRetryWindow 存量关键词标签尝试升级到大模型归纳的最小间隔。
	keywordRetryWindow = 5 * time.Minute
	// keywordRetryTimeout 列资产时顺带升级存量标签的单次模型包线。
	keywordRetryTimeout = 6 * time.Second
)

// scopeFor 取得（必要时建立）某个 Agent 的稳定归属投影。
//
// 有 agent_id 时以本站投影为准：首次遇到该 Agent，向 C31 核归属后固定一个
// 人可读的 domain（有名用名，未名用创建时间）；之后再改名也不改 domain，
// 老经验不会断到别的 Agent 下。同名冲突时追加序号，避免两个未命名助手混在一起。
// 没有 agent_id 时保持旧路径（domain 由调用方给），兼容既有 API 调用方。
func (s *Service) scopeFor(ctx context.Context, sess iam.Session, agentID, domain string) (contract.AgentScope, error) {
	if strings.TrimSpace(agentID) == "" {
		return contract.AgentScope{
			AgentID: "", UserID: sess.Subject, TenantID: sess.TenantID,
			Domain: strings.TrimSpace(domain),
		}, nil
	}
	if s.store == nil {
		return contract.AgentScope{}, missing("store")
	}
	if scope, ok, err := s.store.GetAgentScope(ctx, sess.TenantID, sess.Subject, agentID); err != nil {
		return contract.AgentScope{}, err
	} else if ok {
		return scope, nil
	}
	if s.agents == nil {
		return contract.AgentScope{}, missing("agents")
	}
	detail, err := s.agents.Get(ctx, agm.GetRequest{
		AgentID: agentID, Actor: sess.Subject, TenantID: sess.TenantID,
	})
	if err != nil {
		return contract.AgentScope{}, downstream("agents", err)
	}
	base := strings.TrimSpace(detail.Name)
	if base == "" {
		base = "未命名 · " + detail.CreatedAt.Local().Format("01/02 15:04")
	}
	if len([]rune(base)) > raw.MaxDomainLen-8 {
		base = string([]rune(base)[:raw.MaxDomainLen-8])
	}
	domain = s.uniqueDomain(ctx, sess, agentID, base)
	now := s.now()
	scope := contract.AgentScope{
		AgentID: agentID, UserID: sess.Subject, TenantID: sess.TenantID,
		Domain: domain, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.PutAgentScope(ctx, scope); err != nil {
		return contract.AgentScope{}, err
	}
	return scope, nil
}

func (s *Service) uniqueDomain(ctx context.Context, sess iam.Session, agentID, base string) string {
	existing, err := s.store.ListAgentScopes(ctx, sess.TenantID, sess.Subject)
	if err != nil {
		return base
	}
	used := map[string]bool{}
	for _, sc := range existing {
		if sc.AgentID != agentID {
			used[sc.Domain] = true
		}
	}
	if !used[base] {
		return base
	}
	for i := 2; i < 100; i += 1 {
		cand := fmt.Sprintf("%s #%d", base, i)
		if !used[cand] {
			return cand
		}
	}
	return base
}

// agentLabelForTagger 给模型看的助手名称，只用于提示词。
func (s *Service) agentLabelForTagger(ctx context.Context, sess iam.Session, scope contract.AgentScope) string {
	if scope.Domain != "" {
		return scope.Domain
	}
	if scope.AgentID == "" || s.agents == nil {
		return "助手"
	}
	detail, err := s.agents.Get(ctx, agm.GetRequest{
		AgentID: scope.AgentID, Actor: sess.Subject, TenantID: sess.TenantID,
	})
	if err == nil && detail.Name != "" {
		return detail.Name
	}
	return "助手"
}

// refreshSpecialty 按该 Agent 名下经验重算专业范围并落盘。
//
// 同步执行但有总超时；模型失败自动降级关键词抽取，保证「录了经验就有标签」。
// 任何内部错误都只记在返回 error 里由调用方忽略，不影响主链路。
func (s *Service) refreshSpecialty(ctx context.Context, sess iam.Session, scope contract.AgentScope) error {
	if scope.AgentID == "" || scope.Domain == "" || s.store == nil || s.records == nil {
		return nil
	}
	materials, count, err := s.agentMaterials(ctx, sess, scope.Domain)
	if err != nil {
		return err
	}
	tags := []string{}
	source := ""
	if len(materials) > 0 {
		tags, source = s.inferSpecialties(ctx, sess, scope, materials)
	}
	scope.ExperienceCount = count
	scope.Specialties = tags
	scope.SpecialtySource = source
	scope.SpecialtyUpdatedAt = s.now()
	scope.UpdatedAt = s.now()
	return s.store.PutAgentScope(ctx, scope)
}

// agentMaterials 读取该归属域下本人的经验正文（文字取原件，语音取转写）。
func (s *Service) agentMaterials(ctx context.Context, sess iam.Session, domain string) ([]string, int, error) {
	recs, err := s.records.List(ctx, raw.ExportFilter{
		Domain: domain, Author: sess.Subject,
	}, sess.TenantID, maxSpecialtyMaterials)
	if err != nil {
		return nil, 0, err
	}
	materials := make([]string, 0, len(recs))
	total := 0
	for _, rec := range recs {
		if rec.TenantID != "" && rec.TenantID != sess.TenantID {
			continue
		}
		if rec.Author != sess.Subject || rec.Domain != domain {
			continue
		}
		text := s.recordText(ctx, rec)
		if text == "" {
			continue
		}
		if total+len([]rune(text)) > maxSpecialtyChars {
			text = string([]rune(text)[:max(0, maxSpecialtyChars-total)])
		}
		if text == "" {
			break
		}
		materials = append(materials, text)
		total += len([]rune(text))
	}
	return materials, len(recs), nil
}

// inferSpecialties 大模型归纳；失败或空结果降级关键词抽取。
func (s *Service) inferSpecialties(ctx context.Context, sess iam.Session, scope contract.AgentScope, materials []string) ([]string, string) {
	label := s.agentLabelForTagger(ctx, sess, scope)
	if s.tagger != nil {
		if tags, err := s.tagger.Tag(ctx, label, materials); err == nil && len(tags) > 0 {
			return trimTags(tags), "llm"
		}
	}
	if tags := keywordSpecialties(materials, label); len(tags) > 0 {
		return tags, "keyword"
	}
	return nil, ""
}

// retryKeywordScope 把降级写入的存量标签尝试升级为大模型归纳。
//
// 历史上 keyword 兜底会把整句碎片当专业范围，而一旦落盘就再也不会重算：
// 这里给这类投影一次自动升级机会，仍失败则保留原标签，并做节流避免反复打模型。
func (s *Service) retryKeywordScope(ctx context.Context, sess iam.Session, scope contract.AgentScope) (contract.AgentScope, bool) {
	if s.tagger == nil || s.store == nil || s.records == nil || scope.AgentID == "" || scope.Domain == "" {
		return scope, false
	}
	key := sess.TenantID + "\x00" + sess.Subject + "\x00" + scope.AgentID
	now := s.now()
	s.specialtyRetryMu.Lock()
	if last, ok := s.specialtyRetryAt[key]; ok && now.Sub(last) < keywordRetryWindow {
		s.specialtyRetryMu.Unlock()
		return scope, false
	}
	s.specialtyRetryAt[key] = now
	s.specialtyRetryMu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, keywordRetryTimeout)
	defer cancel()
	if err := s.refreshSpecialty(rctx, sess, scope); err != nil {
		return scope, false
	}
	updated, ok, err := s.store.GetAgentScope(ctx, sess.TenantID, sess.Subject, scope.AgentID)
	if err != nil || !ok {
		return scope, false
	}
	return updated, true
}

func trimTags(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, maxSpecialtyTags)
	for _, t := range in {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] || !contract.ValidSpecialtyTag(t) {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) == maxSpecialtyTags {
			break
		}
	}
	return out
}

// 兜底词表：常见虚词、泛词，不能拿来当「专业范围」。
var specialtyStopwords = map[string]bool{
	"我们": true, "你们": true, "他们": true, "这个": true, "那个": true, "一个": true,
	"需要": true, "应该": true, "可以": true, "不能": true, "如果": true, "但是": true,
	"因为": true, "所以": true, "然后": true, "就是": true, "不是": true, "没有": true,
	"进行": true, "使用": true, "通过": true, "以及": true, "或者": true, "时候": true,
	"问题": true, "方法": true, "情况": true, "内容": true, "工作": true, "时间": true,
	"什么": true, "怎么": true, "如何": true, "为什么": true, "以下": true, "以上": true,
	"必须": true, "应当": true, "不得": true, "补充": true, "包括": true, "其中": true,
	"另外": true, "注意": true, "相关": true, "主要": true, "一般": true, "通常": true,
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "have": true, "will": true, "are": true, "was": true, "you": true,
}

// 常见专业词收尾字：用于给中文候选词排序，压低「跨词边界」的滑窗碎片。
const specialtyTailRunes = "器机备检测断障修护维管控制服务客单同账量质全产线统系能耗率度压温振动声响应承座环件料品案例项目程序法规则析估价审批核验收发货运储存配送置调试校准行转停启询诉赔销采招聘训导划报告书档"

// keywordSpecialties 在模型不可用时从经验正文抽取主题词，并优先沿用助手名称。
//
// 宁缺毋滥：任何照抄原句、带数字阈值、带条件/动作结构的片段都会被
// ValidSpecialtyTag 拦下；没有可靠主题词时不编标签，也不把句子碎片当专业范围。
func keywordSpecialties(materials []string, agentLabel string) []string {
	out := make([]string, 0, maxSpecialtyTags)
	if label := contract.AgentLabelSpecialty(agentLabel); label != "" {
		out = append(out, label)
	}
	counts := map[string]int{}
	for _, text := range materials {
		seen := map[string]bool{}
		runes := []rune(text)
		// 英文词（纯字母，不含数字）
		start := -1
		for i, r := range runes {
			if unicode.IsLetter(r) && r < 128 {
				if start < 0 {
					start = i
				}
				continue
			}
			if start >= 0 {
				w := strings.ToLower(string(runes[start:i]))
				if len(w) >= 3 && len(w) <= 20 && !specialtyStopwords[w] {
					seen[w] = true
				}
				start = -1
			}
		}
		if start >= 0 {
			w := strings.ToLower(string(runes[start:]))
			if len(w) >= 3 && len(w) <= 20 && !specialtyStopwords[w] {
				seen[w] = true
			}
		}
		// 中文 n-gram（只在连续汉字段内取）
		segStart := -1
		for i := 0; i <= len(runes); i += 1 {
			han := i < len(runes) && unicode.Is(unicode.Han, runes[i])
			if han && segStart < 0 {
				segStart = i
			}
			if !han && segStart >= 0 {
				seg := runes[segStart:i]
				for n := 2; n <= 4 && n <= len(seg); n += 1 {
					for j := 0; j+n <= len(seg); j += 1 {
						w := string(seg[j : j+n])
						if !specialtyStopwords[w] && contract.ValidSpecialtyTag(w) {
							seen[w] = true
						}
					}
				}
				segStart = -1
			}
		}
		for w := range seen {
			counts[w] += 1
		}
	}
	type cand struct {
		word  string
		score float64
	}
	joined := strings.Join(materials, "\n")
	list := make([]cand, 0, len(counts))
	for w, n := range counts {
		// 多条经验时要求跨经验复现；单条经验时要求词在文中重复出现，避免瞎猜。
		if len(materials) > 1 && n < 2 {
			continue
		}
		if len(materials) == 1 && strings.Count(joined, w) < 2 {
			continue
		}
		score := float64(n) * (1 + 0.25*float64(len([]rune(w))-2))
		if strings.ContainsRune(specialtyTailRunes, []rune(w)[len([]rune(w))-1]) {
			score += 0.5
		}
		list = append(list, cand{word: w, score: score})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].word < list[j].word
	})
	for _, c := range list {
		// 去掉已被更长入选词包含的短词，避免「设备」与「设备管理」并列。
		contained := false
		for _, picked := range out {
			if strings.Contains(picked, c.word) || strings.Contains(c.word, picked) {
				contained = true
				break
			}
		}
		if contained {
			continue
		}
		out = append(out, c.word)
		if len(out) == maxSpecialtyTags {
			break
		}
	}
	return out
}

// recordText 取一条经验的可读正文：文字取原件，语音取转写原文。
//
// List 返回的记录不带 Transcript（C08 只在 Get 时回填），所以语音经验
// 必须按 TranscriptRef 读对象；这条路径同时服务于专业范围归纳与历史列表。
func (s *Service) recordText(ctx context.Context, rec raw.Record) string {
	if text := strings.TrimSpace(rec.Transcript); text != "" {
		return text
	}
	ref := ""
	switch {
	case rec.TranscriptRef != "":
		ref = rec.TranscriptRef
	case rec.Source == raw.SourceText && rec.SourceRef != "":
		ref = rec.SourceRef
	}
	if ref == "" || s.records == nil {
		return ""
	}
	body, err := s.records.Content(ctx, ref)
	if err != nil {
		return ""
	}
	if len(body) > 4096 {
		body = body[:4096]
	}
	return strings.TrimSpace(string(body))
}
