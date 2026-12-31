package boot

// 平台租户标识只有一处取值。
//
// 为什么需要一条判据而不是一句注释：`platform` 这个字符串在两处各写一次，
// 而且**不可能合成一个**——装配层（boot）在 L2 之上，C14 在 L2，
// 反向 import 会把分层打穿。两处一旦漂开，症状是"写进去时算平台租户的，
// 按租户列的时候谁都不算"：实例建过、清单里没有，而且两边各自都说得通。
//
// 这条判据是那个字符串唯一会被真正比对的地方。
import (
	"testing"

	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

func TestPlatformTenantMatchesCreatorContract(t *testing.T) {
	if PlatformTenant != cre.PlatformTenant {
		t.Fatalf("平台租户两处不一致：装配层 %q / C14 契约 %q（按租户列实例会漏掉无租户的实例）",
			PlatformTenant, cre.PlatformTenant)
	}
}
