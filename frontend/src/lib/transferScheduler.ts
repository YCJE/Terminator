// 传输并发调度：同一个 SSH 会话最多同时执行 3 个传输任务，其余排队。
//
// sftp 客户端共享同一条 SSH 连接，同时发起几十个传输会让通道排队、
// 进度事件互相挤占，整体速度反而更慢。这里按会话做简单的并发上限，
// 队列中的任务在传输面板里显示为"排队中"，开始执行前不会触碰后端。

const MAX_CONCURRENT_PER_SESSION = 3;

interface QueueEntry {
    id: string;
    run: () => Promise<void>;
    /** 排队期间被取消时的回调：让等待该任务的调用方得以结束 */
    onCancel?: () => void;
}

interface SessionQueue {
    active: number;
    /** 排队 + 执行中的任务 ID：同一任务重复入队会让两个请求并发写同一目标 */
    ids: Set<string>;
    pending: QueueEntry[];
}

const queues = new Map<string, SessionQueue>();

function ensureQueue(sessionId: string): SessionQueue {
    const existing = queues.get(sessionId);
    if (existing) return existing;
    const queue: SessionQueue = {active: 0, ids: new Set(), pending: []};
    queues.set(sessionId, queue);
    return queue;
}

function startEntry(sessionId: string, queue: SessionQueue, entry: QueueEntry): void {
    queue.active++;
    // run 内部负责把错误写回传输队列，这里只保证槽位最终释放
    void entry.run()
        .catch(() => {})
        .finally(() => {
            queue.active--;
            queue.ids.delete(entry.id);
            const next = queue.pending.shift();
            if (next) {
                startEntry(sessionId, queue, next);
                return;
            }
            // 队列可能已被 clearScheduledTransfers 摘除（断线/擦除），而同一
            // 会话随后又建了新队列：无条件 delete 会把新队列从 Map 中误删，
            // 之后的传输将绕过并发上限与同 ID 去重。只删除自己这一份。
            if (queue.active === 0 && queues.get(sessionId) === queue) queues.delete(sessionId);
        });
}

/**
 * 把任务加入调度队列。
 * run 必须自行捕获错误并更新传输队列状态；本函数不感知任务成败。
 *
 * 同一会话内同一 id 只会存在一个条目：调用方可能因为组件卸载/重挂而重复
 * 触发（例如续传按钮），重复入队会让两次请求并发写同一个续传临时文件。
 */
export function scheduleTransfer(
    sessionId: string,
    id: string,
    run: () => Promise<void>,
    onCancel?: () => void,
): void {
    const queue = ensureQueue(sessionId);
    if (queue.ids.has(id)) return;
    queue.ids.add(id);
    const entry: QueueEntry = {id, run, onCancel};
    if (queue.active >= MAX_CONCURRENT_PER_SESSION) {
        queue.pending.push(entry);
        return;
    }
    startEntry(sessionId, queue, entry);
}

/** 取消一个仍在排队的任务；已开始执行的任务返回 false（应由 CancelTransfer 处理） */
export function cancelScheduledTransfer(sessionId: string, id: string): boolean {
    const queue = queues.get(sessionId);
    if (!queue) return false;
    const index = queue.pending.findIndex((entry) => entry.id === id);
    if (index < 0) return false;
    const [removed] = queue.pending.splice(index, 1);
    if (removed) queue.ids.delete(removed.id);
    removed?.onCancel?.();
    // 同 finally：只清理仍然是当前队列的这个对象，避免误删后来新建的队列
    if (queue.active === 0 && queue.pending.length === 0 && queues.get(sessionId) === queue) {
        queues.delete(sessionId);
    }
    return true;
}

/** 会话断开/关闭时丢弃该会话的排队任务，避免之后对已失效会话发起传输 */
export function clearScheduledTransfers(sessionId: string): void {
    const queue = queues.get(sessionId);
    if (!queue) return;
    // 先摘除并清空 pending，再通知取消：
    // 1) 只调 onCancel 而保留条目时，仍在执行的任务结束会从 pending 取出
    //    下一个继续启动，已取消的传输照样发到已失效的会话上；
    // 2) 先摘除可让 onCancel 中同步重新入队的任务进入新队列，
    //    而不是加进这个马上被丢弃的队列。
    queues.delete(sessionId);
    const dropped = queue.pending;
    queue.pending = [];
    for (const entry of dropped) {
        entry.onCancel?.();
    }
}
