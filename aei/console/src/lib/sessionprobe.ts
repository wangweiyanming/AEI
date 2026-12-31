// 启动探测的取舍：哪些路由上该去问「我登录了吗」。
//
// 会话探测的口径是 GET /api/portal/prefs（唯一「必须登录才能读」的最轻入口），
// 它在未登录时必然回 401。**在登录页、注册页上探测，问的是一个已知答案的问题**：
// 用户还没登录，得到 401 是正常的，但这个请求会在浏览器网络面板里留一条红色
// 记录，把「登录转换期到底哪一步 401 了」这条排障线索搅浑（实测）。
//
// 单独成文件是为了能被判据直接跑（不依赖 React / 路由上下文）。
export const PUBLIC_ROUTES = ["/login", "/register"];

// shouldProbeSession 只有**受保护路由**上才值得探测会话。
//
// 判据用「前缀 + 边界」而不是 startsWith 裸比：`/login-help` 不是登录页，
// 它得探测；`/login/step2` 是登录页的子路径，不该探测。
export function shouldProbeSession(pathname: string): boolean {
  const path = (pathname || "/").split("?")[0].split("#")[0];
  for (const route of PUBLIC_ROUTES) {
    if (path === route || path.startsWith(route + "/")) {
      return false;
    }
  }
  return true;
}
