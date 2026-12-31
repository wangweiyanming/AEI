package contract

import (
	"context"

	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// l4Authz 授权（C26）替身。
//
// 四条通道（旧C30—旧C33）的派发动作要过 C26 的 execute 必检，
// 未装配即 fail-closed——契约测试装配的是「端口齐备」的形态，因此默认注入
// 这个全放行替身。「无授权拒 / 未装配拒 / 留痕」的判据用例在 impl 与
// boot 各有专门文件，这里不重复铺。
type l4Authz struct{}

func (l4Authz) Authorize(context.Context, iam.AuthorizeRequest) (iam.Decision, error) {
	return iam.Decision{Allowed: true, PolicyID: "test:l4"}, nil
}
