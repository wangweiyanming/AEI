// 创建对话的后两步：回答一轮、提交。
//
// **为什么这两步在 C33 而不是 C31**：C31 卡面写明它不设 `Answer` / `Commit`
// 入口——多一个入口，「只有对话式创建一种方式」就多一处需要各自守住的判据。
// 那条理由今天仍然成立，所以这里也不新增判据：用户那一句原样转给 C14，
// 槽位怎么判、模块怎么选、实例怎么落，全在 C14 里。
//
// 本站**只多守一条 C14 守不到的**：会话归属。C14 的 `Answer` / `Commit`
// 只认会话标识、不校验调用者，所以「这个会话是不是你的」只能由站点问。
package userportal

import (
	"context"
	"strings"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// AnswerCreate 把一轮回答原样转给 C14，返回下一问或装配预览。
//
// 判据顺序：请求校验 → 会话主体 → **归属** → 委派。归属放在委派之前，
// 是因为「替别人答一轮」的后果比「多问一句」严重得多：答进去的内容会进
// 别人的业务规约，而那份规约三个月后会被当成当事人说过的话
func (s *Service) AnswerCreate(ctx context.Context, req contract.AnswerCreateRequest) (cre.AnswerResult, error) {
	if err := req.Validate(); err != nil {
		return cre.AnswerResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return cre.AnswerResult{}, err
	}
	if s.creators == nil {
		return cre.AnswerResult{}, missing("creators")
	}
	if _, err := s.creationOwner(ctx, sess, req.SessionID); err != nil {
		return cre.AnswerResult{}, err
	}
	out, err := s.creators.Answer(ctx, cre.AnswerRequest{
		SessionID: req.SessionID,
		Utterance: req.Utterance,
		TraceID:   req.TraceID,
	})
	if err != nil {
		return cre.AnswerResult{}, downstream("creators", err)
	}
	// 留痕记「问到了哪一槽」，不记答案原文：答案会在业务规约里，
	// 审计再抄一份就成了两处真相（而两处真相迟早对不上）
	details := map[string]any{}
	if out.Question != nil {
		details["slot"] = string(out.Question.Slot)
	}
	if out.Preview != nil {
		details["components"] = len(out.Preview.Components)
		details["modules"] = len(out.Preview.ModulesEnabled)
	}
	s.emit(ctx, sess, "answer_create", "agent_create:"+req.SessionID, auditcontract.ResultSuccess, details)
	return out, nil
}

// CommitCreate 在归属校验与确认位之后委派 C14.Commit，再（可选）委派 C31.Update 写名字。
//
// 绑定值从哪来，是本方法唯一一处「取值判断」：
//   - 请求里给了（`bindings.model` 非空）→ 用请求的，来源记 `request`
//   - 没给 → 用**部署形态的绑定**（单机形态下模型是 echo、模板是
//     `standard-report@1.0`，这两件事是部署事实），来源记 `deployment`
//   - 两者都没有 → 端口级不可用，**不编一个**
//
// 判「给没给」只看 `model`：模型是五类绑定里唯一每一项装配都必然用到的，
// 缺它 C14 一定报 `RTM-422-002`。所以「没给模型」与「什么都没给」在结果上
// 等价，不必再区分一次——多一个 `len(...)==0` 的判据，就多一处可能与
// C14 的 `checkBindings` 分叉的地方
//
// **命名是第二步，且与创建不同事务**。三件事说清楚：
//
//  1. 名字**不进** `CommitRequest`：它不是装配事实，进槽位模型会让「改个名字」
//     变成「重新装配一次」（指纹、版本、预览全都跟着动）；
//  2. 名字写失败**不回滚创建**：回滚等于让用户重试，而重试会建出第二个 Agent
//     ——那比「名字没存上」坏得多。失败如实进回执的 `NameStatus` / `NameError`；
//  3. 失败的两种来源分开说：重名（用户能自己改）与下游不可用（改也没用）。
//     合成一句「命名失败」，用户会一直试同一个名字。
func (s *Service) CommitCreate(ctx context.Context, req contract.CommitCreateRequest) (contract.CreatedAgent, error) {
	if err := req.Validate(); err != nil {
		return contract.CreatedAgent{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.CreatedAgent{}, err
	}
	if s.creators == nil {
		return contract.CreatedAgent{}, missing("creators")
	}
	if _, err := s.creationOwner(ctx, sess, req.SessionID); err != nil {
		return contract.CreatedAgent{}, err
	}

	bindings, source := req.Bindings, "request"
	// 部署绑定是**每次创建时向部署形态要一份**，不是构造时拍的一张照片
	// 模型配置可以在运行期热重载，照片会让「配置改了、
	// 新建的 Agent 还是老模型」，而那种症状与「彻底没修」分不开。
	if strings.TrimSpace(bindings.Model) == "" && s.deploymentBindings != nil {
		bindings, source = s.deploymentBindings(), "deployment"
	}
	if strings.TrimSpace(bindings.Model) == "" {
		return contract.CreatedAgent{}, unavailable("bindings")
	}

	inst, err := s.creators.Commit(ctx, cre.CommitRequest{
		SessionID: req.SessionID,
		Confirmed: req.Confirmed,
		// Operator **取会话主体**，不取请求体：站点这一层最容易写成「照抄请求体」，
		// 而那一处错了之后，审计里「谁建的 Agent」就变成调用方自己填的字符串
		Operator: sess.Subject,
		Bindings: bindings,
		TraceID:  req.TraceID,
	})
	if err != nil {
		return contract.CreatedAgent{}, downstream("creators", err)
	}
	out := contract.CreatedAgent{AgentInstance: inst, NameStatus: contract.NameStatusNone}
	if name := agm.NormalizeName(req.Name); name != "" {
		out.NameStatus, out.NameError = contract.NameStatusSaved, ""
		if _, uerr := s.assignName(ctx, sess, inst.AgentID, name, req.TraceID); uerr != nil {
			out.NameStatus = contract.NameStatusFailed
			out.NameError = nameFailureText(uerr)
		}
	}
	s.emit(ctx, sess, "commit_create", "agent:"+inst.AgentID, auditcontract.ResultSuccess, map[string]any{
		"bindings_source": source,
		"version":         inst.Version,
		// 命名结局也进审计：回执只在这一次请求里活着，而「建了但没起上名」
		// 是事后要能查出来的事实（用户会来问「我明明填了名字」）。
		"name_status": out.NameStatus,
	})
	return out, nil
}

// assignName 把名字交给 C31 写（**唯一入口**，便于判据钉住「只走这条路」）。
//
// 不自己写 Profile：名字的归一、判重键、同主体下唯一、授权，全在 C31。
// 站点这边只把「谁、哪个 Agent、叫什么」递过去——多写一句判重就是造第二份判据。
func (s *Service) assignName(ctx context.Context, sess iam.Session, agentID, name, traceID string) (agm.Result, error) {
	if s.agents == nil {
		return agm.Result{}, missing("agents")
	}
	patchName := name
	return s.agents.Update(ctx, agm.UpdateRequest{
		AgentID:  agentID,
		Patch:    agm.Patch{Name: &patchName},
		Reason:   "创建时命名",
		Operator: sess.Subject,
		TenantID: sess.TenantID,
		TraceID:  traceID,
	})
}

// nameFailureText 把命名失败转成一句给人看的话。
//
// **重名与不可用必须分开说**：重名时用户改个名字就好，说成「服务不可用」
// 他会一直重试同一个名字；反过来把不可用说成「重名」，他会去改一个
// 本来没问题的名字。C31 的重名报文把原因放在 `details.why` 里（教训 119），
// 所以这里读 details，读不到才退回类目话术。
func nameFailureText(err error) string {
	if e, ok := perrors.As(err); ok && e != nil {
		// `Details` 是 `map[string]any`：取出来必须断言，不然拼进句子的是一个
		// 接口值（打印成 `%!s(...)`）。断言失败就当作没给原因，退回类目话术。
		if why, ok := e.Details["why"].(string); ok {
			if why = strings.TrimSpace(why); why != "" {
				return why + "（可到资产页改名）"
			}
		}
	}
	return "名字没存上（下游暂时不可用；可到资产页改名）"
}

// creationOwner 问出创建会话并核对归属。
//
// 「不存在」报 404、「不是你的」报 403——与本站任务绑定、经验记录的归属口径
// 一致（`ErrNotFound` 的注释写的就是这条）。两处口径分叉的后果不是安全问题，
// 是排障问题：同一个越权现象在两个入口给出两种码，查的人会以为是两种原因
func (s *Service) creationOwner(ctx context.Context, sess iam.Session, sessionID string) (cre.Session, error) {
	cur, err := s.creators.GetSession(ctx, sessionID)
	if err != nil {
		return cre.Session{}, downstream("creators", err)
	}
	if strings.TrimSpace(cur.UserID) != "" && cur.UserID != sess.Subject {
		return cre.Session{}, contract.ErrDenied.Clone().
			WithDetail("why", "创建会话不属于当前主体")
	}
	if cur.TenantID != "" && sess.TenantID != "" && cur.TenantID != sess.TenantID {
		return cre.Session{}, contract.ErrDenied.Clone().
			WithDetail("why", "创建会话与当前会话不在同一租户")
	}
	return cur, nil
}
