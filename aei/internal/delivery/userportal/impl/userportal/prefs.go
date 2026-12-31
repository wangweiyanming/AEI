package userportal

import (
	"context"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
)

// GetPrefs 读语言偏好：读本站用户属性，未设置时回落 C29 的默认语言。
func (s *Service) GetPrefs(ctx context.Context, req contract.AuthRequest) (contract.Prefs, error) {
	if err := req.Validate(); err != nil {
		return contract.Prefs{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.Prefs{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "portal:preferences"); err != nil {
		return contract.Prefs{}, err
	}
	return s.prefs(ctx, sess)
}

func (s *Service) prefs(ctx context.Context, sess iam.Session) (contract.Prefs, error) {
	if s.store == nil {
		return contract.Prefs{}, missing("store")
	}
	locale, _, err := s.store.GetLocale(ctx, sess.TenantID, sess.Subject)
	if err != nil {
		return contract.Prefs{}, unavailable("store")
	}
	if locale == "" {
		locale = l10n.DefaultLocale
	}
	return contract.Prefs{Locale: locale}, nil
}

// SetPrefs 修改语言偏好：locale 先经 C29 的已登记清单校验，再写本站用户属性。
func (s *Service) SetPrefs(ctx context.Context, req contract.PrefsRequest) (contract.Prefs, error) {
	if err := req.Validate(); err != nil {
		return contract.Prefs{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.Prefs{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionWrite, "portal:preferences"); err != nil {
		s.emit(ctx, sess, "preferences", "portal:preferences", auditcontract.ResultDenied, nil)
		return contract.Prefs{}, err
	}
	if s.store == nil {
		return contract.Prefs{}, missing("store")
	}
	if req.Locale != nil {
		if err := s.checkLocale(ctx, *req.Locale); err != nil {
			return contract.Prefs{}, err
		}
		if err := s.store.PutLocale(ctx, sess.TenantID, sess.Subject, *req.Locale); err != nil {
			return contract.Prefs{}, unavailable("store")
		}
		s.meter.Gauge(contract.MetricLocaleActive).Set(1)
	}
	s.emit(ctx, sess, "preferences", "portal:preferences", auditcontract.ResultSuccess, map[string]any{
		"locale_changed": req.Locale != nil,
	})
	return s.prefs(ctx, sess)
}

func (s *Service) checkLocale(ctx context.Context, locale string) error {
	if s.loc == nil {
		return missing("loc")
	}
	items, err := s.loc.ListLocales(ctx)
	if err != nil {
		return unavailable("loc")
	}
	for _, item := range items {
		if item.Code == locale {
			return nil
		}
	}
	return contract.ErrBadPreference.Clone().WithDetail("field", "locale").
		WithDetail("value", locale).WithDetail("why", "该语言未在 C29 登记")
}
