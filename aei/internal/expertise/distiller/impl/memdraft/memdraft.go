// Package memdraft 是 C09 草稿存储的单机实现（single 形态与测试用）。
//
// 生产形态换 C23 时只替换装配层的这一个 Option，实现侧不动。
//
// 一处必须说清楚的：草稿会被覆盖写（`Put` 同 id 覆盖），
// 但覆盖的只有状态演进（draft → confirmed）——**已确认的草稿不再接受改写**，
// 否则"这份草稿当时确认了什么"就会变成一笔说不清的账。
package memdraft

import (
	"context"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/distiller/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Memory 内存草稿库。
type Memory struct {
	mu        sync.Mutex
	byID      map[string]contract.Draft
	byFP      map[string]string
	failPut   bool // 测试开关：模拟写入失败
	failGet   bool // 测试开关：模拟读取失败
	available bool
}

// New 构造内存草稿库。
func New() *Memory {
	return &Memory{
		byID:      map[string]contract.Draft{},
		byFP:      map[string]string{},
		available: true,
	}
}

// SetFailPut 模拟写入失败（契约测试与故障注入用）。
func (m *Memory) SetFailPut(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failPut = v
}

// SetFailGet 模拟读取失败（契约测试与故障注入用）。
func (m *Memory) SetFailGet(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failGet = v
}

// SetAvailable 模拟存储整体不可用（Health 转 down）。
func (m *Memory) SetAvailable(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.available = v
}

// Put 写入或推进一份草稿。
func (m *Memory) Put(_ context.Context, d contract.Draft) error {
	if d.ID == "" {
		return errors.Wrap(contract.ErrBadInput.Code, "草稿缺少 id", nil)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPut || !m.available {
		return errors.Wrap(contract.ErrUnavailable.Code, "草稿存储不可用", nil)
	}
	if prev, ok := m.byID[d.ID]; ok && prev.Status == contract.StatusConfirmed {
		// 已确认的草稿是复盘证据，不接受改写。
		return errors.Wrap(contract.ErrAlreadyConfirmed.Code, "已确认的草稿不可改写", nil)
	}
	m.byID[d.ID] = d
	if d.Fingerprint != "" {
		m.byFP[d.Fingerprint] = d.ID
	}
	return nil
}

// Get 取一份草稿。
func (m *Memory) Get(_ context.Context, id string) (contract.Draft, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failGet || !m.available {
		return contract.Draft{}, errors.Wrap(contract.ErrUnavailable.Code, "草稿存储不可用", nil)
	}
	d, ok := m.byID[id]
	if !ok {
		return contract.Draft{}, errors.Wrap(contract.ErrNoDraft.Code, "草稿不存在："+id, nil)
	}
	return d, nil
}

// ByFingerprint 按指纹查草稿。
func (m *Memory) ByFingerprint(_ context.Context, fp string) (contract.Draft, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failGet || !m.available {
		return contract.Draft{}, false, errors.Wrap(contract.ErrUnavailable.Code, "草稿存储不可用", nil)
	}
	id, ok := m.byFP[fp]
	if !ok {
		return contract.Draft{}, false, nil
	}
	d, ok := m.byID[id]
	return d, ok, nil
}

// Health 三态健康检查。
func (m *Memory) Health() health.Report {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available {
		return health.Report{Component: contract.Component, Status: health.Down,
			Reason: "草稿存储不可用", CheckedAt: nowUTC()}
	}
	return health.Report{Component: contract.Component, Status: health.Healthy, CheckedAt: nowUTC()}
}

func nowUTC() time.Time { return time.Now().UTC() }
