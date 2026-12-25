/**
 * 从终端输出字节流中提取 OSC 7 目录上报（`ESC ] 7 ; file://host/path BEL|ST`，兼容 C1 OSC `0x9d` 与 C1 ST `0x9c`）。
 *
 * 只做字节级扫描：高频输出（如 cat 大文件）下若先把整块数据解码成字符串，
 * 会产生大量临时对象。这里只在线性扫描中命中控制序列，未命中即返回。
 */

const ESC = 0x1b;
const C1_OSC = 0x9d;
const C1_ST = 0x9c;
const CAN = 0x18;
const SUB = 0x1a;
const BEL = 0x07;
const BACKSLASH = 0x5c;
// Linux 单路径上限 4096 字节，URI 百分号编码最坏膨胀 3 倍；16KB 足以容纳完整深路径。
const MAX_CARRY = 16 * 1024;

interface Osc7ParseResult {
    path: string;
    rest: number;
    cancelled?: boolean;
}

export function createOsc7Parser(onPath: (path: string) => void) {
    let carry = new Uint8Array(0);
    // 上一个 OSC 7 头超过 MAX_CARRY 仍未结束时，跳过其剩余载荷直到终止符，再恢复正常扫描。
    let skippingLongOsc = false;

    const findTerminator = (data: Uint8Array, from: number): { end: number; skip: number; cancelled: boolean } | null => {
        for (let i = from; i < data.length; i++) {
            const b = data[i];
            if (b === BEL || b === C1_ST) return { end: i, skip: 1, cancelled: false };
            if (b === CAN || b === SUB) return { end: i, skip: 1, cancelled: true };
            if (b === ESC) {
                if (i + 1 >= data.length) return null; // 末尾 ESC 等待下一块确认
                if (data[i + 1] === BACKSLASH) return { end: i, skip: 2, cancelled: false };
                // ESC 后非 \：当前 OSC 无效终止，ESC 本身留给外层继续扫描
                return { end: i, skip: 0, cancelled: true };
            }
        }
        return null;
    };

    const parse = (segment: Uint8Array, introLen: number): Osc7ParseResult | null => {
        const term = findTerminator(segment, introLen);
        if (!term) return null;

        if (term.cancelled) {
            return { path: "", rest: term.end + term.skip, cancelled: true };
        }

        let uri = "";
        for (let i = introLen; i < term.end; i++) uri += String.fromCharCode(segment[i]);
        if (!uri.startsWith("file://")) return { path: "", rest: term.end + term.skip };
        const slash = uri.indexOf("/", 7);
        if (slash < 0) return { path: "", rest: term.end + term.skip };

        let path = uri.slice(slash);
        try {
            path = decodeURIComponent(path);
        } catch {
            // 非法百分号编码时保留原样
        }
        if (!path.startsWith("/") || /[\x00-\x1f\x7f]/.test(path)) {
            return { path: "", rest: term.end + term.skip };
        }
        return { path, rest: term.end + term.skip };
    };

    const findIntro = (data: Uint8Array, offset: number): { start: number; introLen: number } | null => {
        for (let i = offset; i < data.length; i++) {
            if (data[i] === ESC && i + 3 < data.length && data[i + 1] === 0x5d && data[i + 2] === 0x37 && data[i + 3] === 0x3b) {
                return { start: i, introLen: 4 };
            }
            if (data[i] === C1_OSC && i + 2 < data.length && data[i + 1] === 0x37 && data[i + 2] === 0x3b) {
                return { start: i, introLen: 3 };
            }
        }
        return null;
    };

    /** 尾部可能截断的 ESC ] 7 ; 或 0x9d 7 ; 前缀长度（通常 0–3 字节，不整段复制尾部大缓冲） */
    const partialPrefixLength = (data: Uint8Array): number => {
        const prefixes = [
            [ESC, 0x5d, 0x37, 0x3b],
            [C1_OSC, 0x37, 0x3b],
        ];
        let keep = 0;
        for (const p of prefixes) {
            const maxK = Math.min(p.length - 1, data.length);
            for (let k = maxK; k >= 1; k--) {
                let match = true;
                for (let j = 0; j < k; j++) {
                    if (data[data.length - k + j] !== p[j]) { match = false; break; }
                }
                if (match) { keep = Math.max(keep, k); break; }
            }
        }
        return keep;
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
            const term = findTerminator(data, 0);
            if (!term) {
                // 终止符未出现：只需保留末尾可能的单个 ESC，供下一块判断 ESC \
                carry = data.length > 0 && data[data.length - 1] === ESC ? data.slice(data.length - 1) : new Uint8Array(0);
                return;
            }
            skippingLongOsc = false;
            offset = term.end + term.skip;
        }

        while (offset < data.length) {
            const intro = findIntro(data, offset);
            if (!intro) {
                const keep = partialPrefixLength(data.subarray(offset));
                const from = data.length - keep;
                carry = keep > 0 ? data.slice(from) : new Uint8Array(0);
                return;
            }

            // 先把前一个 OSC 之前已扫描过的偏移推进
            const result = parse(data.subarray(intro.start), intro.introLen);
            if (!result) {
                const pending = data.subarray(intro.start);
                if (pending.length > MAX_CARRY) {
                    // 超限不整头丢弃导致后续 OSC 失步：转为跳过模式等待终止符
                    skippingLongOsc = true;
                    carry = data.slice(Math.max(intro.start, data.length - 1));
                    if (carry[0] !== ESC) carry = new Uint8Array(0);
                    return;
                }
                carry = data.slice(intro.start);
                return;
            }
            if (result.path) onPath(result.path);
            offset = intro.start + result.rest;
        }

        carry = new Uint8Array(0);
    };
}
