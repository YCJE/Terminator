// 终端信号解析：从字节流中提取 OSC 9 / OSC 777 桌面通知与 OSC 133 命令结束标记。
//
// 这些控制序列由远端程序或 shell 集成脚本输出，xterm.js 会忽略它们，
// 因此这里只做旁路解析，不修改写入终端的原始数据。
// 解析器只对 OSC 头（ESC ] 或 C1 0x9d）做线性扫描，未命中时不产生额外对象。
// 终止符遵循 VT500 状态机：BEL(0x07)、C1 ST(0x9c)、ESC \ 结束序列；
// CAN(0x18) / SUB(0x1a) 取消当前序列（不触发回调）；OSC 内非 \ 的 ESC 终止当前序列并保留 ESC 继续扫描。

const ESC = 0x1b;
const C1_OSC = 0x9d;
const C1_ST = 0x9c;
const CAN = 0x18;
const SUB = 0x1a;
const BEL = 0x07;
const BACKSLASH = 0x5c;
const MAX_CARRY = 16 * 1024;

export interface TerminalSignalHandlers {
    /** OSC 9 / OSC 777 通知 */
    onNotify?: (title: string, body: string) => void;
    /** OSC 133;D 命令结束（$? 可解析时带回退出码） */
    onCommandDone?: (exitCode: number | null) => void;
}

/** 解析 `9;xxx` / `777;notify;title;body` / `133;D` 载荷 */
function handleOsc(code: number, payload: string, handlers: TerminalSignalHandlers): void {
    if (code === 9) {
        const text = payload.trim();
        if (text) handlers.onNotify?.("", text);
        return;
    }
    if (code === 777) {
        const parts = payload.split(";");
        if (parts[0] === "notify") {
            const title = (parts[1] ?? "").trim();
            const body = parts.slice(2).join(";").trim();
            if (title || body) handlers.onNotify?.(title, body);
        }
        return;
    }
    if (code === 133) {
        const parts = payload.split(";");
        if (parts[0] === "D") {
            const exitCode = parts[1] !== undefined ? Number.parseInt(parts[1], 10) : Number.NaN;
            handlers.onCommandDone?.(Number.isFinite(exitCode) ? exitCode : null);
        }
    }
}

export function createTerminalSignalParser(handlers: TerminalSignalHandlers) {
    let carry = new Uint8Array(0);
    let skippingLongOsc = false;

    const parseOsc = (segment: Uint8Array): { consumed: number; cancelled: boolean; payload: string | null } => {
        const introLen = segment[0] === ESC ? 2 : 1;
        let cursor = introLen;
        while (cursor < segment.length) {
            const byte = segment[cursor];
            if (byte < 0x30 || byte > 0x39) break;
            cursor++;
        }
        if (cursor >= segment.length) return { consumed: -1, cancelled: true, payload: null };
        if (segment[cursor] !== 0x3b) return { consumed: introLen, cancelled: true, payload: null };
        cursor++;

        for (let i = cursor; i < segment.length; i++) {
            const b = segment[i];
            if (b === BEL || b === C1_ST) {
                let payload = "";
                for (let j = cursor; j < i; j++) payload += String.fromCharCode(segment[j]);
                return { consumed: i + 1, cancelled: false, payload };
            }
            if (b === CAN || b === SUB) {
                return { consumed: i + 1, cancelled: true, payload: null };
            }
            if (b === ESC) {
                if (i + 1 >= segment.length) return { consumed: -1, cancelled: true, payload: null };
                if (segment[i + 1] === BACKSLASH) {
                    let payload = "";
                    for (let j = cursor; j < i; j++) payload += String.fromCharCode(segment[j]);
                    return { consumed: i + 2, cancelled: false, payload };
                }
                return { consumed: i, cancelled: true, payload: null };
            }
        }
        return { consumed: -1, cancelled: true, payload: null };
    };

    const codeOf = (segment: Uint8Array): number => {
        const introLen = segment[0] === ESC ? 2 : 1;
        let cursor = introLen;
        let code = 0;
        while (cursor < segment.length) {
            const b = segment[cursor];
            if (b < 0x30 || b > 0x39) break;
            code = code * 10 + (b - 0x30);
            cursor++;
        }
        return code;
    };

    return (bytes: Uint8Array) => {
        if (bytes.length === 0) return;

        let data: Uint8Array;
        if (carry.length > 0) {
            data = new Uint8Array(carry.length + bytes.length);
            data.set(carry, 0);
            data.set(bytes, carry.length);
        } else {
            data = bytes;
        }

        let offset = 0;
        if (skippingLongOsc) {
            let found = false;
            for (let i = 0; i < data.length; i++) {
                const b = data[i];
                if (b === BEL || b === C1_ST || b === CAN || b === SUB) {
                    offset = i + 1;
                    found = true;
                    break;
                }
                if (b === ESC) {
                    if (i + 1 >= data.length) {
                        carry = data.slice(i);
                        return;
                    }
                    offset = data[i + 1] === BACKSLASH ? i + 2 : i;
                    found = true;
                    break;
                }
            }
            if (!found) {
                carry = data.length > 0 && data[data.length - 1] === ESC ? data.slice(data.length - 1) : new Uint8Array(0);
                return;
            }
            skippingLongOsc = false;
        }

        while (offset < data.length) {
            let start = -1;
            let introLen = 2;
            for (let i = offset; i < data.length; i++) {
                if (data[i] === ESC && i + 1 < data.length && data[i + 1] === 0x5d) {
                    start = i;
                    introLen = 2;
                    break;
                }
                if (data[i] === C1_OSC) {
                    start = i;
                    introLen = 1;
                    break;
                }
            }
            if (start < 0) {
                // 只有末尾可能是 OSC 头前缀（末尾 ESC，或末尾 ESC ] / 末尾单独 0x9d）时才保留
                if (data[data.length - 1] === ESC) {
                    carry = data.slice(data.length - 1);
                } else if (data.length >= 2 && data[data.length - 2] === ESC && data[data.length - 1] === 0x5d) {
                    carry = data.slice(data.length - 2);
                } else if (data[data.length - 1] === C1_OSC) {
                    carry = data.slice(data.length - 1);
                } else {
                    carry = new Uint8Array(0);
                }
                return;
            }

            const sub = data.subarray(start);
            // 先检查头部长度与 ';' 是否已在当前缓冲中
            let headCursor = introLen;
            while (headCursor < sub.length && sub[headCursor] >= 0x30 && sub[headCursor] <= 0x39) headCursor++;
            if (headCursor >= sub.length) {
                // 数字编号尚未收全
                if (sub.length > MAX_CARRY) {
                    skippingLongOsc = true;
                    carry = new Uint8Array(0);
                    return;
                }
                carry = data.slice(start);
                return;
            }

            const code = codeOf(sub);
            const result = parseOsc(sub);
            if (result.consumed < 0) {
                const pending = sub;
                if (pending.length > MAX_CARRY) {
                    skippingLongOsc = true;
                    carry = new Uint8Array(0);
                    return;
                }
                carry = data.slice(start);
                return;
            }
            if (result.payload !== null && !result.cancelled) {
                handleOsc(code, result.payload, handlers);
            }
            // 注意：遇到 ESC 非 \ 终止时 consumed 指向该 ESC，保证 offset 严格前进
            offset = start + Math.max(result.consumed, introLen === 1 ? 1 : 2);
        }

        carry = new Uint8Array(0);
    };
}
