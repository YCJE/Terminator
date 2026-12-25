import Zmodem, { type ZmodemDetection, type ZmodemSentry } from "zmodem.js";

/** 单个待上传文件：字节内容已在内存中（ZMODEM 上传要求先知道文件大小） */
export interface ZmodemUploadFile {
    name: string;
    bytes: Uint8Array;
}

/** 传输过程中的状态事件，由 UI 层翻译成提示文案 */
export type ZmodemEvent =
    | { kind: "download-start"; name: string; size: number }
    | { kind: "download-done"; name: string; size: number }
    | { kind: "download-skipped"; name: string }
    | { kind: "upload-start"; count: number }
    | { kind: "upload-done"; count: number; skipped: number }
    | { kind: "canceled" };

export interface ZmodemHooks {
    /** 非协议数据写回终端 */
    writeToTerminal: (bytes: Uint8Array) => void;
    /** 协议数据发送给远端（base64，避免 Wails 字符串传输破坏二进制） */
    sendToRemote: (bytesBase64: string) => void;
    /** 下载时询问本地保存路径；返回 null 表示用户取消 */
    pickSavePath: (suggestedName: string) => Promise<string | null>;
    /** 把收到的字节写入本地文件 */
    saveBinary: (path: string, contentBase64: string) => Promise<void>;
    onEvent: (event: ZmodemEvent) => void;
    onError: (message: string) => void;
}

/** 单个文件上限：与后端 ReadBinary/SaveBinary 的 128MB 上限一致 */
const MAX_FILE_BYTES = 128 << 20;
/**
 * 声明大小之外允许的少量容差（兼容个别 sz 实现对大小字段的轻微偏差），
 * 但仍受 MAX_FILE_BYTES 硬顶约束。关键是在 on_input 回调里边收边计数、超限立即抛错中止，
 * 而不是等全部收进内存后才检查。
 */
const DECLARED_SIZE_SLACK = 256 * 1024;
/** 发出 rz 后远端未开始传输的最长等待时间 */
const UPLOAD_TIMEOUT_MS = 20_000;
/**
 * 协议会话的空闲上限：传输过程中若连续这么久既没有远端数据、也没有发出数据，
 * 视为对端已卡死。zmodem.js 自身没有整体超时，`send_offer` / `accept` 的
 * Promise 会一直挂起，导致会话永远不清空、后续上传被永久拒绝。
 */
const SESSION_IDLE_TIMEOUT_MS = 60_000;
/**
 * 收到 ZRQINIT 后到收到第一个真实文件要约（ZFILE）的最长等待时间。
 * 正常 sz 在我们回复 ZRINIT 后毫秒级即发出 ZFILE；若超过 15s 仍只有非 ZMODEM 输出
 * （例如远端 `cat` 的日志里恰好含 ZRQINIT 字符串），视为误检测并静默释放终端输入。
 */
const PRE_OFFER_TIMEOUT_MS = 15_000;
/**
 * 单次喂给 zmodem.js 的分片大小上限。
 * zmodem.js 内部用 `this._input_buffer.push.apply(this._input_buffer, input)`（以及
 * sentry 的 `cache.push.apply`）追加字节；V8 对单次 apply 参数数有硬上限（实测 125000
 * 通过、131072 抛 RangeError: Maximum call stack size exceeded），而 SSH 输出批次
 * 经常达到 128KB+。一旦超限抛 RangeError 且被外层 catch 吞掉，整段正常终端输出就会静默丢失。
 * 按 16KB 切片喂入对协议流完全透明且永远低于参数上限。
 */
const CONSUME_CHUNK_BYTES = 16 * 1024;
/**
 * 会话内部未解析输入缓冲（_input_buffer）上限。
 * 合法子包 ≤ 几十 KB，若积压超过 4MB 说明对端在发送无 ZDLE 帧尾终止的无限字节流，
 * 继续解析只会把 JS number[] 撑到数亿字节并阻塞主线程，必须立即中止。
 */
const MAX_INTERNAL_INPUT_BUFFER = 4 * 1024 * 1024;
/** 会话异常结束时写回终端的残留字节上限（防止把超大二进制协议缓冲刷到屏幕上） */
const MAX_LEFTOVER_WRITEBACK = 64 * 1024;

class SessionClosedError extends Error {
    constructor() {
        super("ZMODEM session closed");
        this.name = "SessionClosedError";
    }
}

class DownloadSizeExceededError extends Error {
    constructor(message: string) {
        super(message);
        this.name = "DownloadSizeExceededError";
    }
}

class ProtocolGarbageOverflowError extends Error {
    constructor() {
        super("ZMODEM 输入缓冲异常积压");
        this.name = "ProtocolGarbageOverflowError";
    }
}

function encodeBase64(bytes: ArrayLike<number>): string {
    let binary = "";
    const chunk = 0x8000;
    for (let i = 0; i < bytes.length; i += chunk) {
        binary += String.fromCharCode(...Array.prototype.slice.call(bytes, i, i + chunk));
    }
    return btoa(binary);
}

function encodeBytesToBase64(bytes: Uint8Array): string {
    return encodeBase64(bytes);
}

function safeBaseName(raw?: string): string {
    const base = (raw ?? "").split(/[\\/]/).pop() ?? "";
    const cleaned = base.replace(/[\u0000-\u001f<>:"|?*]/g, "").trim();
    return cleaned || "zmodem-file";
}

/**
 * ZMODEM 桥接器：把终端字节流交给 zmodem.js 检测/协商，
 * 协议数据直接发往远端，普通数据仍写回终端。
 */
export class ZmodemBridge {
    private readonly hooks: ZmodemHooks;
    private readonly sentry: ZmodemSentry;
    private pending: { files: ZmodemUploadFile[]; timer: ReturnType<typeof setTimeout> } | null = null;
    private session: any = null;
    private sessionRole: "receive" | "send" | null = null;
    /** 收到会话里是否已经见过真实的 ZFILE 文件要约（区分真实 sz 与误含的 ZRQINIT 日志） */
    private offerSeen = false;
    private saveChain: Promise<void> = Promise.resolve();
    private disposed = false;
    private idleTimer: ReturnType<typeof setTimeout> | null = null;
    private preOfferTimer: ReturnType<typeof setTimeout> | null = null;
    /** 会话提前结束/中止时唤醒所有仍在 await accepted 的下载任务，防止 saveChain 永久卡死 */
    private sessionClosedReject: ((err: Error) => void) | null = null;
    /** 会话级共享的结束 Promise（只创建一次，供该会话所有 offer 的 race 复用） */
    private sessionEndedPromise: Promise<never> | null = null;

    constructor(hooks: ZmodemHooks) {
        this.hooks = hooks;
        this.sentry = new Zmodem.Sentry({
            to_terminal: (octets: ArrayLike<number>) => {
                if (!this.disposed) this.hooks.writeToTerminal(new Uint8Array(octets));
            },
            sender: (octets: ArrayLike<number>) => {
                if (this.disposed) return;
                this.touchIdleTimer();
                this.hooks.sendToRemote(encodeBase64(octets));
            },
            on_detect: (detection: ZmodemDetection) => this.handleDetect(detection),
            on_retract: () => {},
        });
    }

    /** 送入终端输出字节；非 ZMODEM 数据会自动写回终端。协议异常在内部消化并完成清理，不外抛。 */
    consume(bytes: Uint8Array): void {
        if (this.disposed || bytes.length === 0) return;
        if (this.session) this.touchIdleTimer();

        let lastSession: any = this.session ?? (this.sentry as any)._zsession ?? null;
        try {
            for (let offset = 0; offset < bytes.length; offset += CONSUME_CHUNK_BYTES) {
                const end = Math.min(offset + CONSUME_CHUNK_BYTES, bytes.length);
                const piece = bytes.length <= CONSUME_CHUNK_BYTES ? bytes : bytes.subarray(offset, end);
                lastSession = this.session ?? (this.sentry as any)._zsession ?? null;
                this.sentry.consume(piece);
                if (this.disposed) return;

                const active = (this.sentry as any)._zsession as any;
                if (active && Array.isArray(active._input_buffer) && active._input_buffer.length > MAX_INTERNAL_INPUT_BUFFER) {
                    throw new ProtocolGarbageOverflowError();
                }
            }
        } catch (err) {
            this.handleConsumeError(err, lastSession);
        }
    }

    /** 登记待上传文件；调用方随后应在终端执行 rz */
    queueUpload(files: ZmodemUploadFile[]): void {
        if (this.session) {
            this.hooks.onError("当前已有 ZMODEM 传输进行中");
            return;
        }
        this.clearPending();
        const timer = setTimeout(() => {
            this.pending = null;
            if (!this.disposed) {
                this.hooks.onError("等待远端 rz 超时，请确认服务器已安装 lrzsz");
            }
        }, UPLOAD_TIMEOUT_MS);
        this.pending = { files, timer };
        this.hooks.onEvent({ kind: "upload-start", count: files.length });
    }

    isActive(): boolean {
        return this.session !== null;
    }

    /**
     * 是否已处于真实文件传输阶段。
     * false 表示仅确认了 ZRQINIT/ZRINIT 头但尚未见到任何文件要约——此时若用户按键，
     * 说明可能是日志里误含 ZMODEM 头，应立即释放会话并把按键原样交给远端而不是吞键。
     */
    isFileTransferring(): boolean {
        if (!this.session) return false;
        if (this.sessionRole === "send") return true;
        return this.offerSeen;
    }

    hasPendingUpload(): boolean {
        return this.pending !== null;
    }

    /**
     * 本地静默释放会话（不发送 CAN/BS 中止序列到远端）：
     * 用于「仅匹配到 ZRQINIT 头、尚未进入文件传输，用户却开始正常敲键盘」的误劫持场景。
     * 若向非 ZMODEM shell 发送 5 个 CAN + 5 个退格（BS），可能触发 termios 行擦除或删掉用户刚敲的命令。
     */
    releaseSessionLocally(): void {
        this.clearPreOfferTimer();
        const session = this.session;
        this.finishSession(session);
        if (!session) return;
        try {
            session._sender = () => {};
            if (typeof session.abort === "function" && !(session.aborted?.())) {
                session.abort();
            }
        } catch {
            // 忽略会话内部状态异常
        }
        if ((this.sentry as any)._zsession === session) {
            (this.sentry as any)._zsession = null;
        }
    }

    /** 用户主动中止（Esc / 文件传输中 Ctrl+C）：发送协议中止序列并清理本地会话 */
    abort(): void {
        this.clearPending();
        this.clearPreOfferTimer();
        const session = this.session;
        this.finishSession(session);
        if (session) {
            try {
                session.abort();
            } catch {
                // 会话可能已结束，忽略
            }
            if (!this.disposed) this.hooks.onEvent({ kind: "canceled" });
        }
    }

    dispose(): void {
        this.disposed = true;
        this.clearPending();
        this.clearPreOfferTimer();
        const session = this.session;
        this.finishSession(session);
        if (session) {
            try {
                session.abort();
            } catch {
                // 会话可能已结束，忽略
            }
        }
    }

    private clearPending(): void {
        if (this.pending) {
            clearTimeout(this.pending.timer);
            this.pending = null;
        }
    }

    private clearIdleTimer(): void {
        if (this.idleTimer !== null) {
            clearTimeout(this.idleTimer);
            this.idleTimer = null;
        }
    }

    private clearPreOfferTimer(): void {
        if (this.preOfferTimer !== null) {
            clearTimeout(this.preOfferTimer);
            this.preOfferTimer = null;
        }
    }

    private touchIdleTimer(): void {
        this.clearIdleTimer();
        if (this.disposed || !this.session) return;
        this.idleTimer = setTimeout(() => this.handleIdleTimeout(), SESSION_IDLE_TIMEOUT_MS);
    }

    private handleIdleTimeout(): void {
        this.idleTimer = null;
        const session = this.session;
        if (!session || this.disposed) return;
        this.finishSession(session);
        try {
            session.abort();
        } catch {
            // ignore
        }
        this.hooks.onError("ZMODEM 传输长时间无响应，已中止");
    }

    /**
     * 处理 consume 内部抛出的协议异常（如远端发 ZABORT 头触发 Unhandled header、
     * 收到 5 个 CAN 触发 peer_aborted、声明大小不实超限、未分帧垃圾字节积压）。
     * 必须在此完成会话清理、把中止符之后的 shell 残留输出交还终端，绝不把键盘永久锁死。
     */
    private handleConsumeError(err: unknown, capturedSession: any): void {
        const session = this.session ?? capturedSession ?? (this.sentry as any)._zsession;

        let leftover: Uint8Array = new Uint8Array(0);
        const isOursError =
            err instanceof DownloadSizeExceededError || err instanceof ProtocolGarbageOverflowError;
        if (!isOursError && session) {
            leftover = extractLeftoverBytes(session, MAX_LEFTOVER_WRITEBACK);
        }

        // finishSession 内部会 reject 挂起中的下载 Promise（SessionClosedError），
        // 那些任务的 catch 看到 SessionClosedError 会安静返回，不会重复弹错误提示。
        this.finishSession(session);

        if (session && typeof session.abort === "function") {
            try {
                if (!session.aborted?.()) session.abort();
            } catch {
                // ignore
            }
        }
        // 双保险：确保 Sentry 不再把后续远端字节喂给一个已经坏掉的会话
        if (session && (this.sentry as any)._zsession === session) {
            (this.sentry as any)._zsession = null;
        }

        // 先写回残留的非协议输出（例如远端中止 sz 后紧跟的 shell 提示符），避免提示符被吞掉
        if (!this.disposed && leftover.length > 0) {
            try {
                this.hooks.writeToTerminal(leftover);
            } catch {
                // ignore
            }
        }

        if (this.disposed) return;
        if (err instanceof DownloadSizeExceededError) {
            this.hooks.onError(err.message);
        } else if (err instanceof ProtocolGarbageOverflowError) {
            this.hooks.onError("ZMODEM 数据流格式异常，已中止本次传输");
        } else if (String((err as { message?: unknown })?.message ?? err).includes("peer_aborted")) {
            // 对端主动中止（例如远端 Ctrl+C 终止了 sz）：友好提示已取消即可
            this.hooks.onEvent({ kind: "canceled" });
        } else {
            this.hooks.onError(errorText(err));
        }
    }

    private handleDetect(detection: ZmodemDetection): void {
        if (this.disposed) {
            try { detection.deny(); } catch { /* ignore */ }
            return;
        }
        if (this.session) {
            // 已有活跃会话时不应再确认新检测（Sentry 在会话期间通常也不会触发新检测，防御性处理）
            try { detection.deny(); } catch { /* ignore */ }
            return;
        }

        let session: any;
        try {
            session = detection.confirm();
        } catch {
            return; // 检测已失效，按普通输出处理
        }
        const role = detection.get_session_role();

        if (role === "receive") {
            this.startReceive(session);
            return;
        }

        // 远端执行了 rz，需要本地作为发送方；没有预选文件时中止会话
        const pending = this.pending;
        if (!pending) {
            try {
                session.abort();
            } catch {
                // ignore
            }
            this.hooks.onError("远端已启动 rz，请先通过菜单选择要上传的文件");
            return;
        }
        clearTimeout(pending.timer);
        this.pending = null;
        this.session = session;
        this.sessionRole = "send";
        this.offerSeen = true;
        this.setupSessionEndTracking(session);
        this.touchIdleTimer();
        void this.sendFiles(session, pending.files);
    }

    private setupSessionEndTracking(session: any): void {
        let rejectFn: ((err: Error) => void) | null = null;
        const ended = new Promise<never>((_, reject) => { rejectFn = reject; });
        // 挂空 catch 防止某些分支未 await race 时出现 unhandled rejection；真正 await 的 race 各自有 catch
        ended.catch(() => {});
        this.sessionEndedPromise = ended;
        this.sessionClosedReject = rejectFn;
        session.on("session_end", () => this.finishSession(session));
    }

    private startReceive(session: any): void {
        this.session = session;
        this.sessionRole = "receive";
        this.offerSeen = false;
        this.setupSessionEndTracking(session);
        this.touchIdleTimer();
        this.clearPreOfferTimer();
        this.preOfferTimer = setTimeout(() => {
            // 迟迟未收到真实文件要约：判定为日志/普通文本中误含 ZRQINIT，静默交还终端
            if (this.session === session && !this.offerSeen && !this.disposed) {
                this.releaseSessionLocally();
            }
        }, PRE_OFFER_TIMEOUT_MS);

        session.on("offer", (offer: any) => {
            if (this.session === session && !this.disposed) this.handleOffer(session, offer);
        });
        session.start().catch((err: unknown) => {
            if (this.session === session) {
                this.finishSession(session);
                if (!this.disposed) this.hooks.onError(errorText(err));
            }
        });
    }

    private handleOffer(session: any, offer: any): void {
        const details = offer.get_details?.() ?? {};
        const name = safeBaseName(details.name);
        // 进入真实文件要约：确认这不是日志误含的 ZRQINIT，取消「假会话」超时
        this.offerSeen = true;
        this.clearPreOfferTimer();

        const sizeKnown = details.size !== undefined && details.size !== null &&
            details.size !== "" && Number.isFinite(Number(details.size)) && Number(details.size) >= 0;
        const size = sizeKnown ? Number(details.size) : 0;

        if (!sizeKnown) {
            try {
                offer.skip();
            } catch {
                // ignore
            }
            this.hooks.onEvent({ kind: "download-skipped", name });
            this.hooks.onError(`${name} 未提供有效的文件大小，已跳过`);
            return;
        }

        if (size > MAX_FILE_BYTES) {
            try {
                offer.skip();
            } catch {
                // ignore
            }
            this.hooks.onEvent({ kind: "download-skipped", name });
            this.hooks.onError(`${name} 超过 ${MAX_FILE_BYTES >> 20} MB 上限，已跳过`);
            return;
        }

        this.hooks.onEvent({ kind: "download-start", name, size });

        // 边收边计数、超限立刻抛错中止，避免先把数 GB 数据 spool 到内存后才发现超过 128MB。
        const limit = Math.min(size + DECLARED_SIZE_SLACK, MAX_FILE_BYTES);
        let received = 0;
        const chunks: Uint8Array[] = [];

        let accepted: Promise<unknown>;
        try {
            accepted = offer.accept({
                on_input: (payload: ArrayLike<number>) => {
                    const len = payload?.length ?? 0;
                    received += len;
                    if (received > limit) {
                        throw new DownloadSizeExceededError(
                            `${name} 实际接收字节超过声明大小（${size} 字节），已中止传输`,
                        );
                    }
                    // payload 引用自 subpacket 内部数组，拷贝一份独立 Uint8Array 后不再访问 subpacket
                    chunks.push(new Uint8Array(payload));
                },
            });
        } catch (err) {
            this.hooks.onError(errorText(err));
            this.abort();
            return;
        }
        // 防止 accept 的 Promise 在会话异常中止时产生 unhandled rejection
        accepted.catch(() => {});

        // 会话关闭竞态：若用户按 Esc/传输中止/远端断开导致会话结束，race 立即抛 SessionClosedError，
        // 使 saveChain 正常流转到下一项而不是永远卡在 await accepted。
        const closedGuard = this.sessionEndedPromise ?? new Promise<never>(() => {});

        this.saveChain = this.saveChain.then(async () => {
            try {
                if (this.disposed) return;
                const path = await this.hooks.pickSavePath(name);
                if (!path) {
                    this.hooks.onEvent({ kind: "download-skipped", name });
                    return;
                }
                await Promise.race([accepted, closedGuard]);

                const bytes = new Uint8Array(received);
                let offset = 0;
                for (const part of chunks) {
                    bytes.set(part, offset);
                    offset += part.length;
                }
                if (bytes.length > MAX_FILE_BYTES) {
                    this.hooks.onError(`${name} 超过 ${MAX_FILE_BYTES >> 20} MB 上限，已丢弃`);
                    return;
                }
                await this.hooks.saveBinary(path, encodeBytesToBase64(bytes));
                if (!this.disposed) {
                    this.hooks.onEvent({ kind: "download-done", name, size: bytes.length });
                }
            } catch (err) {
                // 用户主动取消、会话结束或组件卸载：不弹多余报错（取消提示由触发方发出）
                if (err instanceof SessionClosedError || this.disposed || session.aborted?.()) return;
                this.hooks.onError(errorText(err));
            }
        });
    }

    private async sendFiles(session: any, files: ZmodemUploadFile[]): Promise<void> {
        // 会话一旦结束（对端关闭、空闲超时、用户 Esc），zmodem.js 的 send_offer/end/close
        // Promise 可能永远不会 settle；用会话结束 Promise 竞态让它们立即拒绝退出，
        // 否则 sendFiles 闭包会把整批上传文件字节一直留在内存里。
        const closedGuard = this.sessionEndedPromise ?? new Promise<never>(() => {});
        const raceClosed = <T>(p: Promise<T>): Promise<T> =>
            Promise.race([p, closedGuard]) as Promise<T>;

        let sent = 0;
        let skipped = 0;
        try {
            for (let index = 0; index < files.length; index++) {
                if (this.disposed || session.aborted?.()) return;
                const file = files[index];
                if (file.bytes.length > MAX_FILE_BYTES) {
                    skipped++;
                    this.hooks.onError(`${file.name} 超过 ${MAX_FILE_BYTES >> 20} MB 上限，已跳过`);
                    continue;
                }
                let remaining = 0;
                for (let i = index; i < files.length; i++) remaining += files[i].bytes.length;

                const transfer: any = await raceClosed<any>(session.send_offer({
                    name: file.name,
                    size: file.bytes.length,
                    mtime: Math.floor(Date.now() / 1000),
                    mode: 0o644,
                    files_remaining: files.length - index,
                    bytes_remaining: remaining,
                }));
                if (!transfer) {
                    skipped++;
                    continue; // 接收方选择跳过该文件
                }
                await raceClosed(transfer.end(file.bytes));
                sent++;
            }
            if (!this.disposed && !session.aborted?.()) {
                await raceClosed(session.close());
                if (!this.disposed) this.hooks.onEvent({ kind: "upload-done", count: sent, skipped });
            }
        } catch (err) {
            // 用户主动 Esc / 会话已关闭触发的错误不再重复弹提示
            if (err instanceof SessionClosedError || this.disposed || session.aborted?.() || errorText(err).includes("already_aborted")) return;
            this.hooks.onError(errorText(err));
            try {
                session.abort();
            } catch {
                // ignore
            }
        } finally {
            this.finishSession(session);
        }
    }

    private finishSession(expectedSession?: any): void {
        // 若旧会话的延迟回调在新会话建立后才到达，不得误清新会话状态
        if (expectedSession && this.session && this.session !== expectedSession) return;
        this.clearIdleTimer();
        this.clearPreOfferTimer();
        this.session = null;
        this.sessionRole = null;
        this.offerSeen = false;

        const rejectClosed = this.sessionClosedReject;
        this.sessionClosedReject = null;
        this.sessionEndedPromise = null;
        if (rejectClosed) {
            try { rejectClosed(new SessionClosedError()); } catch { /* ignore */ }
        }
    }
}

function extractLeftoverBytes(session: any, maxBytes: number): Uint8Array {
    try {
        const buf = session._input_buffer;
        if (!Array.isArray(buf) || buf.length === 0) return new Uint8Array(0);
        const n = Math.min(buf.length, maxBytes);
        return new Uint8Array(buf.slice(0, n));
    } catch {
        return new Uint8Array(0);
    }
}

function errorText(err: unknown): string {
    if (err instanceof Error) return err.message;
    if (typeof err === "string") return err;
    return String(err);
}
