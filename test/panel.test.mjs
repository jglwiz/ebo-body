// Offline tests for the actual inline panel. Never contact a bridge or open a camera.
// Run with node --test test/panel.test.mjs (Node 20+). No package installation.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';
import { setImmediate as flush } from 'node:timers/promises';

const html = readFileSync(new URL('../web/ebo.html', import.meta.url), 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1];

function element(dataset = {}) {
    const classes = new Set();
    const attrs = new Map();
    return Object.assign(new EventTarget(), {
        dataset, style: { setProperty() {} }, firstElementChild: {}, lastElementChild: {},
        classList: {
            contains: name => classes.has(name),
            add: (...names) => names.forEach(name => classes.add(name)),
            remove: (...names) => names.forEach(name => classes.delete(name)),
            toggle: (name, on) => on ? classes.add(name) : classes.delete(name),
        },
        setAttribute: (k, v) => attrs.set(k, String(v)),
        getAttribute: k => attrs.get(k) ?? null,
        removeAttribute: k => attrs.delete(k),
        append() {}, setPointerCapture() {}, querySelector: () => ({}), close() {},
        getBoundingClientRect: () => ({ top: 0, left: 0, width: 270, height: 270 }),
    });
}

function panel(storage = new Map()) {
    const elements = new Map();
    const byId = id => {
        if (!elements.has(id)) elements.set(id, element());
        return elements.get(id);
    };
    const pad = Object.fromEntries(['fwd', 'back', 'left', 'right'].map(dir => [dir, element({dir})]));
    const qbtns = Object.fromEntries(['480p_low', '480p', '1080p'].map(q => [q, element({q})]));
    const document = Object.assign(element(), {
        getElementById: byId, createElementNS: element, querySelector: byId,
        querySelectorAll: selector => {
            if (selector === '[data-dir]') return Object.values(pad);
            if (selector === '.qbtn') return Object.values(qbtns);
            return [];
        },
    });
    const window = element(), timers = new Map(), calls = [];
    window.localStorage = {
        getItem: key => storage.get(key) ?? null,
        setItem: (key, value) => storage.set(key, value),
    };
    let now = 100, nextReply = null;
    const env = {
        document, window, AbortSignal, performance: { now: () => now },
        setInterval(fn, ms) { timers.set(ms, fn); return ms; },
        clearInterval(ms) { timers.delete(ms); },
        setTimeout() {}, clearTimeout() {},
        async fetch(path, options) {
            if (path === 'info') return new Promise(() => {}); // No real status poll.
            calls.push([path, options.body ? JSON.parse(options.body) : null]);
            if (path === 'drive' && nextReply) {
                const response = nextReply;
                nextReply = null;
                await response;
            }
            if (path === 'record/marker') {
                return { ok: true, json: async () => ({ ok: true, marker_count: calls.filter(c => c[0] === 'record/marker').length }) };
            }
            if (path === 'record/discard') {
                const payload = options.body ? JSON.parse(options.body) : {};
                return { ok: true, json: async () => ({ ok: true, recording: { discarded: !!payload.discarded } }) };
            }
            return { ok: true, json: async () => ({ ok: true }) };
        },
    };
    runInNewContext(source, env);
    const frame = () => runInNewContext('lastDraw=performance.now(); allowDrive(true)', env);
    frame();
    function emit(el, name, fields = {}) {
        el.dispatchEvent(Object.assign(new Event(name, {cancelable: true}), fields));
    }
    return {
        calls, pad, qbtns, byId, emit, frame, window, document, env,
        syncInfo(info, live = true) {
            env.__info = info;
            env.__live = live;
            runInNewContext('updateControls(__info, __live)', env);
        },
        adjust(name, value) {
            const input = byId(name);
            input.valueAsNumber = value;
            input.oninput();
            input.onchange();
        },
        key: (key, down = true, repeat = false) =>
            emit(document, down ? 'keydown' : 'keyup', { key, repeat }),
        async tick(ms = 66) { now += ms; timers.get(66)?.(); await flush(); },
        delayDrive() {
            let ack, fail;
            nextReply = new Promise((resolve, reject) => { ack = resolve; fail = reject; });
            return {ack, fail};
        },
    };
}

test('held keys steer and straighten without a stop between vectors', async () => {
    const t = panel();
    t.key('ArrowUp');
    await flush();
    t.key('ArrowLeft');
    await t.tick();
    t.key('ArrowLeft', false);
    await t.tick();
    t.key('ArrowUp', false);
    await t.tick();
    assert.deepEqual(t.calls, [
        ['drive', { ly: .4, rx: 0 }],
        ['drive', { ly: .4, rx: -.1 }],
        ['drive', { ly: .4, rx: 0 }],
        ['stop', null],
    ]);
});

test('two fingers mix directions and losing the last pointer stops the drive', async () => {
    const t = panel();
    t.emit(t.pad.back, 'pointerdown', {button: 0, pointerId: 1});
    await flush();
    t.emit(t.pad.right, 'pointerdown', {button: 0, pointerId: 2});
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: -.4, rx: .1}]);
    t.emit(t.pad.back, 'pointerup', {pointerId: 1});
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: 0, rx: .15}]);
    t.emit(t.pad.right, 'lostpointercapture', {pointerId: 2});
    await t.tick();
    assert.equal(t.calls.at(-1)[0], 'stop');
});

test('joystick clamps speed, and cancelled pointer does not resume', async () => {
    const t = panel(), joy = t.byId('joy');
    const pointer = {button: 0, pointerId: 3, clientX: 300, clientY: -30};
    t.emit(joy, 'pointerdown', pointer);
    await flush();
    const {ly, rx} = t.calls[0][1];
    assert.ok(Math.abs(ly - .4 * Math.SQRT1_2) < .001);
    assert.ok(Math.abs(rx - .1 * Math.SQRT1_2) < .001);
    t.emit(joy, 'pointercancel', pointer);
    t.emit(joy, 'pointermove', pointer);
    await t.tick();
    assert.deepEqual(t.calls.map(c => c[0]), ['drive', 'stop']);
});

for (const cause of ['space', 'blur', 'hidden', 'stalled video']) {
    test(cause + ' clears input until a new press', async () => {
        const t = panel();
        t.key('ArrowUp');
        await flush();
        if (cause === 'space') t.key(' ');
        if (cause === 'blur') t.emit(t.window, 'blur');
        if (cause === 'hidden') {
            t.document.hidden = true;
            t.emit(t.document, 'visibilitychange');
            t.document.hidden = false;
        }
        if (cause === 'stalled video') await t.tick(750);
        t.frame();
        t.key('ArrowUp', true, true);
        await t.tick();
        assert.deepEqual(t.calls.map(c => c[0]), ['drive', 'stop']);
    });
}

for (const reply of ['ack', 'fail']) {
    test('stop is repeated after late drive ' + reply + ' and a new press still works', async () => {
        const t = panel();
        const delayed = t.delayDrive();
        t.key('ArrowUp');
        await t.tick();
        t.key('ArrowUp', false);
        assert.deepEqual(t.calls.map(c => c[0]), ['drive', 'stop']);
        delayed[reply]();
        await flush();
        assert.equal(t.calls[2][0], 'stop');
        t.key('ArrowDown');
        await flush();
        assert.deepEqual(t.calls.at(-1), ['drive', {ly: -.4, rx: 0}]);
    });
}

test('a failed command brakes immediately and clears the held direction', async () => {
    const t = panel();
    const delayed = t.delayDrive();
    t.key('ArrowDown');
    delayed.fail();
    await flush();
    await t.tick();
    assert.equal(t.calls[1][0], 'stop');
    assert.equal(t.calls.filter(c => c[0] === 'drive').length, 1);
    t.key('ArrowRight');
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: 0, rx: .15}]);
});

test('a fresh press waits for the pending stop and sends only the latest direction', async () => {
    const t = panel();
    const delayed = t.delayDrive();
    t.key('ArrowUp');
    t.key('ArrowUp', false);
    t.key('ArrowLeft');
    await t.tick();
    assert.deepEqual(t.calls.map(c => c[0]), ['drive', 'stop']);
    delayed.ack();
    await flush();
    assert.deepEqual(t.calls.map(c => c[0]), ['drive', 'stop', 'stop', 'drive']);
    assert.deepEqual(t.calls.at(-1)[1], {ly: 0, rx: -.15});
});

test('record keeps the motion guard without interrupting continuous driving', async () => {
    const t = panel();
    t.key('ArrowUp');
    await flush();
    await t.byId('recbtn').onclick();
    await t.tick();
    assert.deepEqual(t.calls, [
        ['drive', {ly: .4, rx: 0}],
        ['record/start', {audio: true, finish_after_motion: true}],
        ['drive', {ly: .4, rx: 0}],
    ]);
});

test('holding either emergency stop blocks a new direction until both are released', async () => {
    const t = panel(), panic = t.byId('panic');
    t.emit(panic, 'pointerdown', {button: 0, pointerId: 1});
    t.key(' ');
    t.key('ArrowLeft');
    t.key(' ', false);
    t.key('ArrowUp');
    await t.tick();
    assert.ok(t.calls.every(([path]) => path === 'stop'));
    t.emit(panic, 'pointerup', {pointerId: 1});
    t.key('ArrowRight');
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: 0, rx: .15}]);
});

test('independent limits persist and switch on release without pulsing stop', async () => {
    const storage = new Map();
    const first = panel(storage);
    first.adjust('travel', 39);
    first.adjust('pivot', 17);
    first.adjust('steering', 9);
    assert.deepEqual(first.calls, []);
    const t = panel(storage);
    t.key('ArrowLeft');
    await flush();
    t.key('ArrowDown');
    await t.tick();
    t.key('ArrowDown', false);
    await t.tick();
    t.key('ArrowLeft', false);
    assert.deepEqual(t.calls, [
        ['drive', {ly: 0, rx: -.17}],
        ['drive', {ly: -.39, rx: -.09}],
        ['drive', {ly: 0, rx: -.17}],
        ['stop', null],
    ]);
});

test('limits change only the intended component of a held command', async () => {
    const t = panel();
    t.key('ArrowUp');
    t.key('ArrowRight');
    await flush();
    t.adjust('pivot', 33);
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: .4, rx: .1}]);
    t.adjust('steering', 4);
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: .4, rx: .04}]);
    t.adjust('travel', 53);
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: .53, rx: .04}]);
    t.key('ArrowUp', false);
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: 0, rx: .33}]);
});

test('near-horizontal joystick drift does not cause forward travel', async () => {
    const t = panel(), joy = t.byId('joy');
    t.emit(joy, 'pointerdown', {button: 0, pointerId: 3, clientX: 30, clientY: 133});
    await flush();
    assert.deepEqual(t.calls[0], ['drive', {ly: 0, rx: -.15}]);
    t.emit(joy, 'pointermove', {pointerId: 3, clientX: 135, clientY: 174});
    await t.tick();
    assert.deepEqual(t.calls.at(-1), ['drive', {ly: -.2, rx: 0}]);
});

test('reset persists, and invalid stored values never increase a limit', () => {
    const storage = new Map();
    const first = panel(storage);
    first.adjust('pivot', 23);
    first.byId('resetLimits').onclick();
    const values = t => ['travel','pivot','steering'].map(k => t.byId(k).value);
    assert.deepEqual(values(panel(storage)), ['40', '15', '10']);
    const key = [...storage.keys()][0];
    for (const invalid of ['{', 'null', '{"travel":81,"pivot":"50","steering":-4}']) {
        storage.set(key, invalid);
        assert.deepEqual(values(panel(storage)), ['40', '15', '10']);
    }
});

test('adjusting a focused slider never starts a motor command', () => {
    const t = panel();
    const slider = Object.assign(t.byId('pivot'), {type:'range'});
    // Simulate a range key event bubbling to the document.
    const event = new Event('keydown', {cancelable:true});
    Object.defineProperty(event, 'target', {value: slider});
    t.document.dispatchEvent(Object.assign(event, {key: 'ArrowRight'}));
    assert.deepEqual(t.calls, []);
    assert.equal(event.defaultPrevented, false);
});

test('recording HUD reflects frame, control, drop, and discard health', () => {
    const t = panel();
    t.syncInfo({
        connected: true, awake: true, frames_received: 500, codec: 'HEVC',
        recording: {
            active: true, elapsed_sec: 12.4, video_frames: 360, control_records: 45,
            marker_count: 2, robot_dropped_frames: 0, tutk_dropped_frames: 0,
            recorder_dropped_frames: 0, control_dropped: 0, discarded: false,
        },
    });
    assert.equal(t.byId('rechealth').hidden, false);
    assert.equal(t.byId('rechealth').textContent, '录 12s · 360 帧 · 45 指令 · 2 标');
    assert.equal(t.byId('rechealth').classList.contains('warn'), false);
    assert.equal(t.byId('markbtn').hidden, false);
    assert.equal(t.byId('discardbtn').hidden, false);
    assert.equal(t.byId('discardbtn').getAttribute('aria-pressed'), 'false');

    t.syncInfo({
        connected: true, awake: true,
        recording: {
            active: true, elapsed_sec: 20, video_frames: 580, control_records: 80,
            robot_dropped_frames: 2, tutk_dropped_frames: 1, recorder_dropped_frames: 0,
            control_dropped: 0, discarded: false,
        },
    });
    assert.ok(t.byId('rechealth').textContent.includes('丢 3 帧'));
    assert.equal(t.byId('rechealth').classList.contains('warn'), true);

    t.syncInfo({
        connected: true, awake: true,
        recording: {
            active: true, elapsed_sec: 22, video_frames: 600, control_records: 82,
            discarded: true,
        },
    });
    assert.ok(t.byId('rechealth').textContent.includes('已作废'));
    assert.equal(t.byId('rechealth').classList.contains('bad'), true);
    assert.equal(t.byId('discardbtn').getAttribute('aria-pressed'), 'true');
});

test('marker shortcut and discard toggle work during recording without interrupting driving', async () => {
    const t = panel();
    // Pressing m while not recording does nothing.
    t.key('m');
    await flush();
    assert.deepEqual(t.calls, []);

    t.syncInfo({
        connected: true, awake: true,
        recording: { active: true, elapsed_sec: 3, video_frames: 90, control_records: 5, discarded: false },
    });
    t.key('ArrowUp');
    await flush();
    t.key('m');
    await flush();
    assert.equal(t.byId('recstatus').textContent, '已打标 (第 1 处)');

    await t.byId('discardbtn').onclick();
    assert.equal(t.byId('discardbtn').getAttribute('aria-pressed'), 'true');
    assert.equal(t.byId('recstatus').textContent, '已将本次录像标为作废');

    await t.byId('discardbtn').onclick();
    assert.equal(t.byId('discardbtn').getAttribute('aria-pressed'), 'false');
    assert.equal(t.byId('recstatus').textContent, '已取消作废标记');

    await t.tick();
    assert.deepEqual(t.calls, [
        ['drive', { ly: .4, rx: 0 }],
        ['record/marker', { label: 'mark', source: 'web' }],
        ['record/discard', { discarded: true, reason: 'web_discard' }],
        ['record/discard', { discarded: false, reason: '' }],
        ['drive', { ly: .4, rx: 0 }],
    ]);
});

test('switching quality stops old stream before POST and ignores clicking active preset', async () => {
    const t = panel();
    const vid = t.byId('vid');
    vid.load = () => { vid._reloaded = (vid._reloaded || 0) + 1; };
    let closedPc = 0;
    t.env.__onClose = () => { closedPc++; };
    runInNewContext('pc = { close() { __onClose(); } }; mode = "webrtc";', t.env);

    t.syncInfo({
        connected: true, awake: true,
        quality: { known: true, preset: '480p', width: 848, height: 480 },
    });

    // Clicking the already-active 480p button does nothing.
    await t.qbtns['480p'].onclick();
    assert.deepEqual(t.calls, []);
    assert.equal(closedPc, 0);

    // Clicking 1080p stops the active WebRTC peer before posting quality switch.
    await t.qbtns['1080p'].onclick();
    assert.equal(closedPc, 1);
    assert.deepEqual(t.calls, [['quality', { preset: '1080p' }]]);
    assert.equal(runInNewContext('qualitySwitching', t.env), false);
});
