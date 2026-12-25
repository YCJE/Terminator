// 终端关键词高亮工具
//
// 设计思路：
// 拦截 SSH 输出的字节数据，解码为文本后识别关键词，
// 用 ANSI 颜色转义序列包裹关键词，使其在终端中以彩色显示。
//
// 使用 TextDecoder 的 stream 模式处理 UTF-8 多字节字符跨包拆分问题：
// TextDecoder 会缓存不完整的尾部字节，在下次 decode() 时拼接，避免乱码。
//
// 安全与正确性约束：
// 1. ANSI 控制序列（CSI / OSC / DCS / APC / ESC 序列）整体作为不可插入标记的段透传，
//    只对普通文本段做高亮，避免把 SGR 插进 OSC 8 超链接 URI、OSC 0 标题或 CSI 参数里。
// 2. 跨包未闭合的控制序列放入 escapeCarry 暂存，下一块拼接后再判断边界，不延迟普通文本上屏。
// 3. 自定义正则的灾难性回溯（ReDoS）通过「自带步数预算的 NFA 回溯 VM」在编译前探测，
//    不使用 JS 原生 RegExp 跑长输入试探（原生回溯一旦指数爆炸无法中断）。

import { sgrForColor } from "@/lib/highlightRules";
import type { HighlightRule } from "@/lib/highlightRules";

/** 关键词规则：文本 + 对应的 ANSI SGR 颜色序列 */
export interface KeywordRule {
    /** 关键词文本 */
    text: string;
    /** ANSI SGR 转义序列，如 '\x1b[1;91m' 表示粗体亮红色 */
    color: string;
}

/** ANSI 重置序列，清除所有文本属性 */
const ANSI_RESET = '\x1b[0m';

/** 自定义规则数量上限，避免大量正则在每块输出上重复执行 */
const MAX_CUSTOM_RULES = 50;
/** 单条正则源码长度上限 */
const MAX_PATTERN_LENGTH = 200;
/** 单块普通文本超过该长度时跳过自定义正则（内置关键词仍生效） */
const MAX_CUSTOM_HIGHLIGHT_TEXT = 8192;
/** 未闭合控制序列暂存上限：超过后原样透传，防止异常字节流让 carry 无限增长 */
const MAX_ESCAPE_CARRY = 8192;

const ESC = 0x1b;

interface TextSegment {
    kind: "text" | "control";
    value: string;
}

/**
 * 在文本中定位一个完整控制序列的结束位置（不含）。
 * 若控制序列未闭合返回 -1；若不是合法控制序列起始返回 -2。
 */
function scanControlSequence(text: string, start: number): number {
    const code = text.charCodeAt(start);
    // C1 单字节控制码（例如直接出现的 0x9d / 0x9b / 0x9c）
    if (code === 0x9d) return scanOscString(text, start + 1);
    if (code === 0x9b) return scanCsi(text, start + 1);
    if (code === 0x9b || (code >= 0x80 && code <= 0x9f)) {
        return code === 0x90 || code === 0x98 || code === 0x9e || code === 0x9f
            ? scanOscString(text, start + 1)
            : start + 1;
    }
    if (code !== ESC) return -2;

    if (start + 1 >= text.length) return -1; // 末尾孤立 ESC，等待下一块判断
    const next = text.charCodeAt(start + 1);
    if (next === 0x5b) return scanCsi(text, start + 2); // ESC [ CSI
    if (next === 0x5d) return scanOscString(text, start + 2); // ESC ] OSC
    // DCS / SOS / PM / APC 字符串序列，均以 ST 结束
    if (next === 0x50 || next === 0x58 || next === 0x5e || next === 0x5f) {
        return scanOscString(text, start + 2);
    }
    // 字符集指定 ESC ( B / ESC ) 0 等三字节序列
    if (next === 0x28 || next === 0x29 || next === 0x2b || next === 0x2d) {
        return start + 3 <= text.length ? start + 3 : -1;
    }
    return start + 2;
}

function scanCsi(text: string, cursor: number): number {
    let i = cursor;
    // 参数字节 0x30-0x3f
    while (i < text.length) {
        const c = text.charCodeAt(i);
        if (c >= 0x30 && c <= 0x3f) i++;
        else break;
    }
    // 中间字节 0x20-0x2f
    while (i < text.length) {
        const c = text.charCodeAt(i);
        if (c >= 0x20 && c <= 0x2f) i++;
        else break;
    }
    if (i >= text.length) return -1;
    const finalByte = text.charCodeAt(i);
    if (finalByte >= 0x40 && finalByte <= 0x7e) return i + 1;
    // 异常终止：吞掉已识别部分，避免把后续文本永久卡在控制序列里
    return i;
}

function scanOscString(text: string, cursor: number): number {
    for (let i = cursor; i < text.length; i++) {
        const c = text.charCodeAt(i);
        if (c === 0x07 || c === 0x9c) return i + 1; // BEL 或 C1 ST
        if (c === 0x18 || c === 0x1a) return i + 1; // CAN / SUB 取消序列
        if (c === ESC) {
            if (i + 1 >= text.length) return -1; // 末尾 ESC，需下一块确认是否为 ESC \
            if (text.charCodeAt(i + 1) === 0x5c) return i + 2; // ST = ESC \
            // VT500 状态机中 OSC 内出现非 \ 的 ESC 会终止当前字符串序列并进入 ESCAPE
            return i;
        }
    }
    return -1;
}

/**
 * 把文本切分为普通文本段与控制序列段。
 * carry 输出未闭合控制序列的原文（不立即写回终端，但绝不会丢字节——下一块必定拼回或原样 flush）。
 */
function splitControlSegments(text: string): { segments: TextSegment[]; carry: string } {
    const segments: TextSegment[] = [];
    let plainStart = 0;
    let i = 0;

    const flushPlain = (end: number) => {
        if (end > plainStart) segments.push({ kind: "text", value: text.slice(plainStart, end) });
    };

    while (i < text.length) {
        const c = text.charCodeAt(i);
        const isC1 = c === 0x9d || c === 0x9b;
        if (c !== ESC && !isC1) {
            i++;
            continue;
        }
        const end = scanControlSequence(text, i);
        if (end === -1) {
            const tail = text.slice(i);
            flushPlain(i);
            if (tail.length <= MAX_ESCAPE_CARRY) {
                return { segments, carry: tail };
            }
            // 超长未闭合序列：直接作为控制段透传，不进入 carry，也不做高亮
            segments.push({ kind: "control", value: tail });
            return { segments, carry: "" };
        }
        if (end === -2 || end <= i) {
            i++;
            continue;
        }
        flushPlain(i);
        segments.push({ kind: "control", value: text.slice(i, end) });
        i = end;
        plainStart = i;
    }

    flushPlain(text.length);
    return { segments, carry: "" };
}

// ──────────────────────────────────────────────────────────────────────────
// 正则 ReDoS 探测：Thompson NFA 编译 + 显式回溯栈模拟（不执行原生 JS 正则）
// ──────────────────────────────────────────────────────────────────────────

type AssertKind = "start" | "end" | "word" | "notword" | "look";

interface ReAst {
    kind: "char" | "assert" | "group";
    chars?: Set<number>;
    anyChar?: boolean;
    assertKind?: AssertKind;
    alts?: ReAst[][];
    min: number;
    max: number; // Infinity 表示无上限
    hasQuant: boolean;
}

class RegexParseFail extends Error {}

function literalChar(ch: number): ReAst {
    return { kind: "char", chars: new Set([ch]), min: 1, max: 1, hasQuant: false };
}

function classAst(cs: Set<number>, anyChar = false): ReAst {
    return { kind: "char", chars: cs, anyChar, min: 1, max: 1, hasQuant: false };
}

function isWordCode(c: number): boolean {
    return (c >= 48 && c <= 57) || (c >= 65 && c <= 90) || (c >= 97 && c <= 122) || c === 95;
}

function predefClass(kind: string): ReAst {
    const set = new Set<number>();
    if (kind === "d" || kind === "D") {
        for (let c = 48; c <= 57; c++) set.add(c);
        return classAst(kind === "d" ? set : invertSet(set));
    }
    if (kind === "w" || kind === "W") {
        for (let c = 0; c < 128; c++) if (isWordCode(c)) set.add(c);
        return classAst(kind === "w" ? set : invertSet(set));
    }
    // s / S
    for (const c of [9, 10, 11, 12, 13, 32]) set.add(c);
    return classAst(kind === "s" ? set : invertSet(set));
}

function invertSet(set: Set<number>): Set<number> {
    const inv = new Set<number>();
    for (let c = 0; c < 128; c++) if (!set.has(c)) inv.add(c);
    return inv;
}

function assertAst(assertKind: AssertKind): ReAst {
    return { kind: "assert", assertKind, min: 1, max: 1, hasQuant: false };
}

function readEscape(src: string, pos: number, inClass: boolean): { node: ReAst; next: number } {
    if (pos >= src.length) throw new RegexParseFail("trailing backslash");
    const ch = src[pos];
    if (!inClass && (ch === "b" || ch === "B")) {
        return { node: assertAst(ch === "b" ? "word" : "notword"), next: pos + 1 };
    }
    if (ch === "d" || ch === "D" || ch === "w" || ch === "W" || ch === "s" || ch === "S") {
        return { node: predefClass(ch), next: pos + 1 };
    }
    const simpleMap: Record<string, number> = { n: 10, t: 9, r: 13, f: 12, v: 11, "0": 0 };
    if (ch in simpleMap) return { node: literalChar(simpleMap[ch]), next: pos + 1 };
    if (ch === "x" && /^[0-9a-fA-F]{2}$/.test(src.slice(pos + 1, pos + 3))) {
        return { node: literalChar(parseInt(src.slice(pos + 1, pos + 3), 16)), next: pos + 3 };
    }
    if (ch === "u" && /^[0-9a-fA-F]{4}$/.test(src.slice(pos + 1, pos + 5))) {
        return { node: literalChar(parseInt(src.slice(pos + 1, pos + 5), 16)), next: pos + 5 };
    }
    return { node: literalChar(src.charCodeAt(pos)), next: pos + 1 };
}

function applyQuant(node: ReAst, src: string, pos: number): { node: ReAst; next: number } {
    if (pos >= src.length) return { node, next: pos };
    const ch = src[pos];
    let min = node.min;
    let max = node.max;
    let hasQuant = true;
    let next = pos + 1;

    if (ch === "*") { min = 0; max = Infinity; }
    else if (ch === "+") { min = 1; max = Infinity; }
    else if (ch === "?") { min = 0; max = 1; }
    else if (ch === "{") {
        const m = /^\{(\d+)(?:,(\d*))?\}/.exec(src.slice(pos));
        if (!m) return { node, next: pos }; // 非合法量词的 { 在 JS 非 u 模式下是字面量
        min = Number(m[1]);
        max = m[2] === undefined ? (m[0].includes(",") ? Infinity : min) : Number(m[2]);
        next = pos + m[0].length;
    } else {
        return { node, next: pos };
    }

    if (min > max) throw new RegexParseFail("quantifier range inverted");
    // 跳过懒惰修饰 ? 或占有修饰 +
    if (src[next] === "?" || src[next] === "+") next++;
    return { node: { ...node, min, max, hasQuant }, next };
}

function parseAlternatives(src: string, start: number, depth: number): { alts: ReAst[][]; next: number; closed: boolean } {
    if (depth > 20) throw new RegexParseFail("nesting too deep");
    const alts: ReAst[][] = [];
    let seq: ReAst[] = [];
    let i = start;

    while (i < src.length) {
        const ch = src[i];
        if (ch === ")") {
            alts.push(seq);
            return { alts, next: i + 1, closed: true };
        }
        if (ch === "|") {
            alts.push(seq);
            seq = [];
            i++;
            continue;
        }

        let atom: ReAst;
        let next: number;
        if (ch === "(") {
            // 处理 (?: / (?= / (?! / (?<= / (?<! / (?i: 等前缀
            let groupStart = i + 1;
            let isAssertGroup = false;
            if (src[groupStart] === "?") {
                if (src[groupStart + 1] === ":") {
                    groupStart += 2;
                } else if (src[groupStart + 1] === "=" || src[groupStart + 1] === "!") {
                    groupStart += 2;
                    isAssertGroup = true;
                } else if (src[groupStart + 1] === "<" && (src[groupStart + 2] === "=" || src[groupStart + 2] === "!")) {
                    groupStart += 3;
                    isAssertGroup = true;
                } else {
                    // (?ims-ims:...) 或 (?i) 形式：扫描到 ':' 或 ')'
                    const m = /^\?([ims-]+)(:|\))/.exec(src.slice(groupStart + 1));
                    if (m) {
                        groupStart = groupStart + 1 + m[0].length;
                        if (m[2] === ")") {
                            // 纯修饰符开关 (?i)，零宽不产生字符匹配
                            seq.push(assertAst("look"));
                            i = groupStart;
                            continue;
                        }
                    } else {
                        throw new RegexParseFail("unsupported group syntax");
                    }
                }
            }
            const parsed = parseAlternatives(src, groupStart, depth + 1);
            if (!parsed.closed) throw new RegexParseFail("unclosed group");
            if (isAssertGroup) {
                // 前瞻断言按保守恒真处理（仍允许其内部分支在外层量词结构中参与回溯）
                atom = assertAst("look");
                next = parsed.next;
            } else {
                atom = { kind: "group", alts: parsed.alts, min: 1, max: 1, hasQuant: false };
                next = parsed.next;
            }
        } else if (ch === "[") {
            let cursor = i + 1;
            let negated = false;
            if (src[cursor] === "^") { negated = true; cursor++; }
            const set = new Set<number>();
            let prevRangeStart: number | null = null;
            while (cursor < src.length && src[cursor] !== "]") {
                let val: number;
                if (src[cursor] === "\\") {
                    const esc = readEscape(src, cursor + 1, true);
                    const codePoint = esc.node.chars && esc.node.chars.size === 1
                        ? [...esc.node.chars][0]
                        : -1;
                    if (codePoint === -1 && esc.node.chars) {
                        for (const v of esc.node.chars) set.add(v);
                        cursor = esc.next;
                        prevRangeStart = null;
                        continue;
                    }
                    val = codePoint === -1 ? src.charCodeAt(cursor + 1) : codePoint;
                    cursor = esc.next;
                } else {
                    val = src.charCodeAt(cursor);
                    cursor++;
                }
                if (val === 45 && prevRangeStart !== null && src[cursor] !== undefined && src[cursor] !== "]") {
                    // 范围 a-z
                    let endVal: number;
                    if (src[cursor] === "\\") {
                        const esc = readEscape(src, cursor + 1, true);
                        endVal = esc.node.chars && esc.node.chars.size === 1 ? [...esc.node.chars][0] : 45;
                        cursor = esc.next;
                    } else {
                        endVal = src.charCodeAt(cursor);
                        cursor++;
                    }
                    if (endVal < prevRangeStart) throw new RegexParseFail("class range inverted");
                    for (let c = prevRangeStart; c <= endVal && c < 512; c++) set.add(c);
                    prevRangeStart = null;
                } else {
                    if (val >= 0 && val < 512) set.add(val);
                    prevRangeStart = val;
                }
            }
            if (src[cursor] !== "]") throw new RegexParseFail("unclosed class");
            atom = negated ? classAst(invertSet(set)) : classAst(set);
            next = cursor + 1;
        } else if (ch === ".") {
            atom = classAst(new Set(), true);
            next = i + 1;
        } else if (ch === "\\") {
            const esc = readEscape(src, i + 1, false);
            atom = esc.node;
            next = esc.next;
        } else if (ch === "^" || ch === "$") {
            atom = assertAst(ch === "^" ? "start" : "end");
            next = i + 1;
        } else if (ch === "*" || ch === "+" || ch === "?") {
            throw new RegexParseFail("nothing to repeat");
        } else {
            atom = literalChar(src.charCodeAt(i));
            next = i + 1;
        }

        if (atom.kind === "assert") {
            // 断言本身不接受量词
            seq.push(atom);
            i = next;
            continue;
        }

        const q = applyQuant(atom, src, next);
        seq.push(q.node);
        i = q.next;
    }

    alts.push(seq);
    return { alts, next: src.length, closed: false };
}

/** NFA 指令（所有指令显式记录 next，不依赖数组物理连续布局） */
interface NfaInst {
    op: "char" | "split" | "match" | "assert";
    next: number;
    t2?: number;
    test?: (code: number) => boolean;
    assertKind?: AssertKind;
}

function compileFlatNfa(rootAlts: ReAst[][]): { prog: NfaInst[]; start: number } {
    const prog: NfaInst[] = [{ op: "match", next: -1 }];
    const matchIdx = 0;

    const compileSeq = (seq: ReAst[], exit: number): number => {
        let entry = exit;
        for (let i = seq.length - 1; i >= 0; i--) entry = compileNode(seq[i], entry);
        return entry;
    };

    const compileSingle = (node: ReAst, exit: number): number => {
        if (node.kind === "assert") {
            const idx = prog.length;
            prog.push({ op: "assert", next: exit, assertKind: node.assertKind ?? "look" });
            return idx;
        }
        if (node.kind === "char") {
            const cs = node.chars ?? new Set<number>();
            const anyChar = !!node.anyChar;
            const idx = prog.length;
            prog.push({ op: "char", next: exit, test: (code: number) => anyChar || cs.has(code) });
            return idx;
        }
        return compileAlts(node.alts ?? [], exit);
    };

    const compileAlts = (alts: ReAst[][], exit: number): number => {
        if (alts.length === 0) return exit;
        if (alts.length === 1) return compileSeq(alts[0], exit);
        const entries = alts.map((alt) => compileSeq(alt, exit));
        let head = entries[entries.length - 1];
        for (let i = entries.length - 2; i >= 0; i--) {
            const sp = prog.length;
            prog.push({ op: "split", next: entries[i], t2: head });
            head = sp;
        }
        return head;
    };

    const compileNode = (node: ReAst, exit: number): number => {
        if (node.kind === "assert") return compileSingle(node, exit);
        const minCount = Math.min(node.min, 16);
        const optCount = node.max === Infinity ? 0 : Math.min(Math.max(node.max - node.min, 0), 16);

        let entry = exit;
        for (let k = 0; k < optCount; k++) {
            const body = compileSingle(node, entry);
            const sp = prog.length;
            prog.push({ op: "split", next: body, t2: entry });
            entry = sp;
        }

        if (node.max === Infinity) {
            if (node.min === 0) {
                const loopSplitIdx = prog.length;
                prog.push({ op: "split", next: -1, t2: exit });
                const body = compileSingle(node, loopSplitIdx);
                prog[loopSplitIdx].next = body;
                entry = loopSplitIdx;
            } else {
                // 先 min-1 份强制副本，最后一份进入循环
                const loopSplitIdx = prog.length;
                prog.push({ op: "split", next: -1, t2: exit });
                const lastBody = compileSingle(node, loopSplitIdx);
                prog[loopSplitIdx].next = lastBody;
                entry = lastBody;
                for (let k = 0; k < Math.max(minCount - 1, 0); k++) {
                    entry = compileSingle(node, entry);
                }
            }
        } else {
            for (let k = 0; k < minCount; k++) entry = compileSingle(node, entry);
        }
        return entry;
    };

    const start = compileAlts(rootAlts, matchIdx);
    return { prog, start };
}

function isWordCodeAt(s: string, idx: number): boolean {
    if (idx < 0 || idx >= s.length) return false;
    return isWordCode(s.charCodeAt(idx));
}

function assertPasses(kind: AssertKind, input: string, pos: number): boolean {
    switch (kind) {
        case "start": return pos === 0;
        case "end": return pos === input.length;
        case "word": return isWordCodeAt(input, pos - 1) !== isWordCodeAt(input, pos);
        case "notword": return isWordCodeAt(input, pos - 1) === isWordCodeAt(input, pos);
        default: return true;
    }
}

function runBoundedBacktrack(prog: NfaInst[], start: number, input: string, budget: number): boolean {
    let steps = 0;
    for (let startPos = 0; startPos <= input.length; startPos++) {
        const stackPc: number[] = [];
        const stackPos: number[] = [];
        let pc = start;
        let pos = startPos;

        while (true) {
            if (++steps > budget) return false; // false 表示触发预算耗尽（高风险）
            const ins = prog[pc];
            if (ins.op === "char") {
                if (pos < input.length && ins.test!(input.charCodeAt(pos))) {
                    pos++;
                    pc = ins.next;
                    continue;
                }
            } else if (ins.op === "split") {
                stackPc.push(ins.t2!);
                stackPos.push(pos);
                pc = ins.next;
                continue;
            } else if (ins.op === "assert") {
                if (assertPasses(ins.assertKind ?? "look", input, pos)) {
                    pc = ins.next;
                    continue;
                }
            } else {
                return true; // 匹配成功（该探测串命中，提前结束本探测串）
            }

            if (stackPc.length === 0) break;
            pc = stackPc.pop()!;
            pos = stackPos.pop()!;
        }
    }
    return true; // 完整跑完回溯过程都未超预算：在该探测串上是安全的
}

/**
 * 结构预检：外层无界量词组内部含有可空或无界量词（如 (a+)+、(a*)*、(a?)*、(\d+\s?)*）。
 * 这类写法几乎没有合理的单词高亮用途，却是典型的指数/多项式放大源。
 * 固定重复如 (\d{2})+（min=max=2）不被误判。
 */
function hasNestedUnboundedQuantifiers(node: ReAst, insideUnbounded: boolean): boolean {
    if (node.kind === "assert") return false;
    if (node.kind === "char") {
        if (insideUnbounded && node.hasQuant && (node.min === 0 || node.max === Infinity)) return true;
        return false;
    }
    const outerUnbounded = insideUnbounded || (node.hasQuant && node.max === Infinity);
    if (insideUnbounded && node.hasQuant && (node.min === 0 || node.max === Infinity)) return true;
    for (const alt of node.alts ?? []) {
        for (const child of alt) {
            if (hasNestedUnboundedQuantifiers(child, outerUnbounded)) return true;
        }
    }
    return false;
}

/**
 * 用有步数硬上限的 NFA 回溯模拟检测灾难性回溯。
 * 无论正则多么畸形，模拟过程都严格在有限步数内结束，绝不会卡死渲染线程。
 */
function isRiskyPattern(source: string): boolean {
    if (source.length > MAX_PATTERN_LENGTH) return true;
    let ast: ReAst[][];
    try {
        const parsed = parseAlternatives(source, 0, 0);
        if (parsed.closed || parsed.next < source.length) return true;
        ast = parsed.alts;
    } catch {
        return true;
    }

    for (const seq of ast) {
        for (const node of seq) {
            if (hasNestedUnboundedQuantifiers(node, false)) return true;
        }
    }

    // 语法合法性交给原生构造器校验（不对长输入执行它）
    let nativeRe: RegExp;
    try {
        nativeRe = new RegExp(source);
    } catch {
        return true;
    }
    // 空串可匹配的规则本就禁止（避免逐字符插入颜色）
    if (nativeRe.test("")) return true;

    let nfa: { prog: NfaInst[]; start: number };
    try {
        nfa = compileFlatNfa(ast);
    } catch {
        return true;
    }

    const probes = [
        "a".repeat(28),
        "a".repeat(28) + "!",
        "ab".repeat(16),
        "ab".repeat(16) + "!",
        "0123456789".repeat(3),
        "a".repeat(14) + "b".repeat(14),
    ];
    for (const probe of probes) {
        if (!runBoundedBacktrack(nfa.prog, nfa.start, probe, 25_000)) {
            return true;
        }
    }
    return false;
}

/**
 * 供设置页预校验：与 compileCustomRules 的拒绝条件保持一致。
 * 语法合法但会被运行时静默跳过的规则（超长、灾难性回溯、可匹配空串）
 * 也必须标为无效，否则用户会以为规则已生效但终端毫无反应。
 */
export function isHighlightPatternValid(pattern: string, regex: boolean): boolean {
    if (!pattern || !regex) return true;
    return !isRiskyPattern(pattern);
}

/**
 * 默认关键词高亮规则
 *
 * 颜色使用 SGR（Select Graphic Rendition）序列：
 * - 1;91 = 粗体亮红色（ERROR / FAIL）
 * - 1;93 = 粗体亮黄色（WARN / WARNING）
 * - 1;96 = 粗体亮青色（INFO）
 * - 1;92 = 粗体亮绿色（success）
 */
export const DEFAULT_KEYWORDS: KeywordRule[] = [
    // 错误类 → 红色
    { text: 'ERROR', color: '\x1b[1;91m' },
    { text: 'Error', color: '\x1b[1;91m' },
    { text: 'error', color: '\x1b[1;91m' },
    { text: 'FAIL', color: '\x1b[1;91m' },
    { text: 'Fail', color: '\x1b[1;91m' },
    { text: 'fail', color: '\x1b[1;91m' },
    { text: 'Failed', color: '\x1b[1;91m' },
    { text: 'failed', color: '\x1b[1;91m' },
    // 警告类 → 黄色
    { text: 'WARN', color: '\x1b[1;93m' },
    { text: 'WARNING', color: '\x1b[1;93m' },
    { text: 'Warn', color: '\x1b[1;93m' },
    { text: 'warn', color: '\x1b[1;93m' },
    { text: 'warning', color: '\x1b[1;93m' },
    // 信息类 → 青色
    { text: 'INFO', color: '\x1b[1;96m' },
    { text: 'Info', color: '\x1b[1;96m' },
    { text: 'info', color: '\x1b[1;96m' },
    // 成功类 → 绿色
    { text: 'SUCCESS', color: '\x1b[1;92m' },
    { text: 'Success', color: '\x1b[1;92m' },
    { text: 'success', color: '\x1b[1;92m' },
];

/**
 * 转义字符串中的正则表达式特殊字符
 * 防止关键词中的特殊字符被当作正则语法解析
 */
function escapeRegExp(s: string): string {
    return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/**
 * 创建关键词高亮处理器
 *
 * 处理器内部维护一个 TextDecoder 实例（stream 模式），
 * 用于正确处理跨数据包的 UTF-8 多字节字符。
 *
 * @param keywords 关键词规则列表，默认使用 DEFAULT_KEYWORDS
 * @returns 处理器对象，包含 process 和 flush 方法
 */
export function createKeywordHighlighter(
    keywords: KeywordRule[] = DEFAULT_KEYWORDS,
    getCustomRules?: () => HighlightRule[],
) {
    const sorted = [...keywords].sort((a, b) => b.text.length - a.text.length);

    const pattern = sorted.length > 0
        ? new RegExp(
            `\\b(${sorted.map((k) => escapeRegExp(k.text)).join('|')})\\b`,
            'g',
        )
        : null;

    const colorMap = new Map(keywords.map((k) => [k.text, k.color]));

    let lastRules: HighlightRule[] | null = null;
    let customMatchers: { re: RegExp; sgr: string }[] = [];

    function compileCustomRules(): { re: RegExp; sgr: string }[] {
        const rules = getCustomRules?.() ?? [];
        if (rules === lastRules) return customMatchers;
        lastRules = rules;

        const result: { re: RegExp; sgr: string }[] = [];
        for (const rule of rules.slice(0, MAX_CUSTOM_RULES)) {
            if (!rule.enabled || !rule.pattern) continue;
            if (rule.regex && isRiskyPattern(rule.pattern)) {
                continue;
            }
            if (!rule.regex && rule.pattern.length > MAX_PATTERN_LENGTH * 2) continue;
            const source = rule.regex ? rule.pattern : escapeRegExp(rule.pattern);
            try {
                if (new RegExp(source).test("")) continue;
                result.push({ re: new RegExp(source, "g"), sgr: sgrForColor(rule.color) });
            } catch {
                // 非法正则静默跳过，设置页会提示规则无效
            }
        }
        customMatchers = result;
        return result;
    }

    const decoder = new TextDecoder('utf-8');
    let escapeCarry = "";

    function highlightPlainText(text: string): string {
        if (!text) return "";
        let result = text;
        if (text.length <= MAX_CUSTOM_HIGHLIGHT_TEXT) {
            for (const { re, sgr } of compileCustomRules()) {
                result = result.replace(re, (match) => `${sgr}${match}${ANSI_RESET}`);
            }
        }
        if (!pattern) return result;
        return result.replace(pattern, (match) => {
            const color = colorMap.get(match);
            return color ? `${color}${match}${ANSI_RESET}` : match;
        });
    }

    function highlight(text: string): string {
        if (!text) return "";
        const { segments, carry } = splitControlSegments(text);
        escapeCarry = carry;
        let out = "";
        for (const seg of segments) {
            out += seg.kind === "control" ? seg.value : highlightPlainText(seg.value);
        }
        return out;
    }

    return {
        process(bytes: Uint8Array): string {
            const decoded = decoder.decode(bytes, { stream: true });
            return highlight(escapeCarry + decoded);
        },

        flush(): string {
            const text = escapeCarry + decoder.decode();
            escapeCarry = "";
            const { segments } = splitControlSegments(text);
            let out = "";
            for (const seg of segments) {
                out += seg.kind === "control" ? seg.value : highlightPlainText(seg.value);
            }
            return out;
        },
    };
}
