// Gate 是「一次只放一个」的同步闸。
//
// 黑盒现象：快速节奏下，loading 期间还能把同一轮再提交一次。
// 根因不是按钮没 disabled，而是**判据的落点错了**——`pending` 是 React 状态，
// 要等一次渲染才落到 `disabled` 属性上；两次触发落在同一帧里时，
// 第二次读到的还是旧值。凡是「用状态挡重入」的地方都有这个窗口。
//
// 所以闸建在一个同步的布尔量上：先关闸，再去做事，结束时开闸。
// 与状态的区别只有一点，但正是这一点决定了防重是否真的成立：
// 状态描述「界面画成什么样」，闸描述「这一刻能不能再进」。
//
// 被挡下的那一次**不报错、不提示**——重复点击不是用户做错了什么，
// 只是同一件事被触发了两次，第二次照旧什么都不做即可。

export interface Gate {
  // busy 只用于调试与断言；判定一律走 run，别在业务里读它。
  readonly busy: boolean;
  // run 闸关着就直接返回 false，什么都不执行；闸开着则执行到落定再开闸。
  run(fn: () => Promise<void>): Promise<boolean>;
}

export function createGate(): Gate {
  let busy = false;
  return {
    get busy() {
      return busy;
    },
    async run(fn: () => Promise<void>): Promise<boolean> {
      if (busy) {
        return false;
      }
      busy = true;
      try {
        await fn();
        return true;
      } finally {
        // 开闸放在 finally：抛错也必须开，否则一次失败会把界面永久锁死——
        // 「防重」变成「只能重来一次」是比重复提交更坏的结果。
        busy = false;
      }
    },
  };
}
