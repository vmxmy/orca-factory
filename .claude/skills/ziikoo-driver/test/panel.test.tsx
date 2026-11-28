import { expect, mock, test } from 'claude-code/testing'
import type { Engine, FoundElement } from 'claude-code/testing'
import type { On, ProcessRunInit, ProcessRunResult } from 'claude-code'

import { GENERATED_SCOPE_STATUS } from './sample-recorded'
import { RECORDED_GEAR_CONFIG, RECORDED_GEAR_MANUAL_CONFIG, RECORDED_GEAR_PROFILE_CONFIG, SAMPLE_CONFIG } from './sample-config'
import { parseConfig, sourceLabel } from '../hooks/config'
import { SAMPLE_CONTROL_LOGS, SAMPLE_ISSUE_LOGS, SAMPLE_LOGS, SAMPLE_RECORDED_ANSI_LOGS } from './sample-logs'
import { NOW, SAMPLE_DOCTOR, SAMPLE_STATUS } from './sample-runtime'
import { SAMPLE_SCENE_BAD_PORT, SAMPLE_SCENE_LISTENING, SAMPLE_SCENE_NO_INTERFACE, SAMPLE_SCENE_NO_TOKEN, SAMPLE_SCENE_PORT_IN_USE } from './sample-scene'

const PANE = {
  plugin: 'ziikoo-driver',
  component: 'Pane',
  requestId: 'ziikoo-driver',
  surface: 'terminal',
  props: {
    title: 'Driver',
    isFocused: true,
    bodyColumns: 100,
    placement: 'dock',
    scroll: { offset: 0, bodyRows: 40 },
    view: {},
  },
} as const

const ran = (result: Partial<ProcessRunResult>): ProcessRunResult => ({
  exitCode: 0,
  stdout: '',
  stderr: '',
  isStdoutTruncated: false,
  isStderrTruncated: false,
  ...result,
})

type Answer = ProcessRunResult | ((nth: number) => ProcessRunResult)

// The test host cannot answer a plugin's $.ui.focus, neither from a test hook nor from an inline plugin beneath,
// so every move fails and the panel's debug line for it names the key it tried.
const FOCUS_LOG = /^focus (\S+) not moved: /

type Late = number | ((nth: number) => number | undefined)

// paneOpen starts the session with the pane already placed, as a hot reload finds it.
const engine = (
  on: On,
  result: ProcessRunResult,
  bySubcommand: Record<string, Answer> = {},
  lateMs: Record<string, Late> = {},
  paneOpen = false,
) => {
  const calls: string[][] = []
  const inits: (ProcessRunInit | undefined)[] = []
  const focused: string[] = []
  const statuses: (string | undefined)[] = []
  const toasts: string[] = []
  const spawns: { argv: readonly string[]; env?: Record<string, string> }[] = []
  const sceneStart = { stdout: undefined as string | undefined }
  const sceneExit = { code: 0, stderr: [] as string[] }
  const clipboard: { texts: string[]; surfaces: (string | undefined)[]; refuse?: 'no-surface' | 'no-clipboard' | 'refused' } = { texts: [], surfaces: [] }
  let isOpen = paneOpen
  const clock = mock.clock(on, { now: NOW })
  on('process.spawn', async function* (_, event) {
    spawns.push(event)
    const bind = event.env?.ZIIKOO_SCENE_BIND ?? 'auto'
    const host = bind === 'auto' || bind === 'nebula1' ? '192.168.99.10' : bind
    const port = Number(event.env?.ZIIKOO_SCENE_PORT) || 43210
    yield { stream: 'stdout', text: sceneStart.stdout ?? `listening http://${host}:${port}/?t=x\n` }
    await clock.sleep(60_000)
    for (const text of sceneExit.stderr) yield { stream: 'stderr', text }
    return { value: { code: sceneExit.code, signal: null } }
  })
  on('session.start', (_, e) => ({ cwd: e.cwd }))
  on('command.register', () => ({ value: { command: 'ziikoo-driver' } }))
  on('ui.open', () => {
    isOpen = true
    return { value: { isPlaced: true } }
  })
  on('ui.log', (_, e) => {
    const key = FOCUS_LOG.exec(e.text)?.[1]
    if (key !== undefined) focused.push(key)
    return { value: undefined }
  })
  on('ui.status', (_, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  on('ui.toast', (_, e) => {
    toasts.push(e.text)
    return { value: undefined }
  })
  on('ui.copy', (_, e) => {
    if (clipboard.refuse !== undefined) return { value: { isCopied: false, reason: clipboard.refuse } }
    clipboard.texts.push(e.text)
    clipboard.surfaces.push(e.surface)
    return { value: { isCopied: true } }
  })
  on('ui.panes', () => ({
    value: isOpen
      ? [{ id: 'ziikoo-driver', title: 'Driver', isShown: true, isFocused: true, isPlaced: true, plugin: 'ziikoo-driver' }]
      : [],
  }))
  // bash runs the logs pipeline, whose argv[1] is -c.
  const subOf = (argv: readonly string[]) => (argv[0] === 'bash' ? 'bash' : (argv[1] ?? ''))
  on('process.run', async (_, e) => {
    calls.push([...e.argv])
    inits.push(e.init)
    const sub = subOf(e.argv)
    const nth = calls.filter(argv => subOf(argv) === sub).length
    const late = lateMs[sub]
    const wait = typeof late === 'function' ? late(nth) : late
    if (wait !== undefined) await clock.sleep(wait)
    const answer = bySubcommand[sub] ?? result
    return { value: typeof answer === 'function' ? answer(nth) : answer }
  })
  return { calls, clipboard, clock, focused, inits, statuses, toasts, spawns, sceneStart, sceneExit }
}

const runCommand = {
  command: 'ziikoo-driver',
  args: '',
  origin: { kind: 'composer' },
  presentation: { isFullscreen: true, columns: 120 },
} as const

const sampleStdout = JSON.stringify(SAMPLE_CONFIG)

const exactText = async (ui: { findAll: (q: { type: string }) => Promise<FoundElement[]> }, text: string) =>
  (await ui.findAll({ type: 'Text' })).filter(one => one.text === text)

const subcommands = (calls: string[][]) => calls.map(argv => argv[1])

test('models page shows and switches gear', async ($, on) => {
  const { calls, clock } = engine(on, ran({ stdout: sampleStdout }), {
    config: nth => ran({ stdout: nth <= 2 ? RECORDED_GEAR_CONFIG : RECORDED_GEAR_MANUAL_CONFIG }),
    gear: ran({}),
  }, { gear: 1000, config: nth => (nth === 2 ? 2000 : undefined) })
  mock.env(on, { USER: 'test-operator' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-models' })
  expect(await exactText(ui, '档位 自动挡 · 打回升档 开 · 小票审查 ≤2')).toHaveLength(1)
  expect(await exactText(ui, '终审')).toHaveLength(1)
  expect(await exactText(ui, '档位来源：agent-graph.env')).toHaveLength(1)
  expect((await ui.find({ key: 'gear-toggle' }))?.props.label).toBe('切换到手动挡')

  const switching = ui.press({ key: 'gear-toggle' })
  await clock.settle()
  expect(await ui.find({ key: 'gear-toggle' })).toBeUndefined()
  expect(await exactText(ui, '档位切换中…')).toHaveLength(1)
  expect(subcommands(calls).filter(one => one === 'gear')).toHaveLength(1)
  expect(calls).toContainEqual([
    'orca-factory-driver', 'gear', 'set', '/home/laoxu/github/orca-factory', 'manual',
    '--operator', 'test-operator', '--reason', 'ziikoo-driver 模型页切换',
  ])
  const stale = ui.press({ key: 'refresh' })
  await clock.settle()
  await clock.advance(1000)
  await switching
  await clock.advance(1000)
  await stale
  expect(subcommands(calls).filter(one => one === 'config')).toHaveLength(3)
  expect(await exactText(ui, '档位 手动挡 · 打回升档 开 · 小票审查 ≤2')).toHaveLength(1)
  expect(await exactText(ui, '档位来源：本机覆盖')).toHaveLength(1)
  expect((await ui.find({ key: 'gear-toggle' }))?.props.label).toBe('切换到自动挡')
  await ui.unmount()
})

test('an older config read retried after a version miss keeps the newer gear snapshot', async ($, on) => {
  const SNAPSHOT = { plugin: 'ziikoo-driver', key: 'snapshot' } as const
  let stored: { value: unknown; version: number } = { value: { shape: 'snapshot-3', value: { kind: 'loading' } }, version: 1 }
  let readySets = 0
  on('state.get', SNAPSHOT, () => ({ value: stored }))
  on('state.set', SNAPSHOT, async (_, e) => {
    const ready = (e.value as { value: { kind: string } }).value.kind === 'ready'
    if (ready && ++readySets === 2) await clock.sleep(1000)
    if (e.ifVersion !== undefined && e.ifVersion !== stored.version) return { value: { isSet: false, version: stored.version } }
    stored = { value: e.value, version: stored.version + 1 }
    return { value: { isSet: true, version: stored.version } }
  })
  const { calls, clock } = engine(on, ran({ stdout: sampleStdout }), {
    config: nth => ran({ stdout: nth <= 2 ? RECORDED_GEAR_CONFIG : RECORDED_GEAR_MANUAL_CONFIG }),
    gear: ran({}),
  })
  mock.env(on, { USER: 'test-operator' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-models' })

  const stale = $.command.run(runCommand)
  await clock.settle()
  await ui.press({ key: 'gear-toggle' })
  await clock.advance(1000)
  await stale
  await ui.press({ key: 'page-models' })
  expect(subcommands(calls).filter(one => one === 'config')).toHaveLength(3)
  expect(await exactText(ui, '档位 手动挡 · 打回升档 开 · 小票审查 ≤2')).toHaveLength(1)
  expect((await ui.find({ key: 'gear-toggle' }))?.props.label).toBe('切换到自动挡')
  await ui.unmount()
})

test('routing accepts override and profile sources; scheduler and environment keep their sources', () => {
  const profiled = parseConfig(RECORDED_GEAR_PROFILE_CONFIG)
  const chain = profiled.repos.find(one => one.name === 'ansible')?.routing.find(one => one.key === 'AGENT_TIER_CHAIN')
  expect(chain?.source).toBe('profile:recording')
  expect(sourceLabel(chain?.source ?? 'default')).toBe('profile:recording')
  expect(profiled.repos[0]?.routing.find(one => one.key === 'AGENT_MODE')?.source).toBe('override')

  const withSource = (part: 'scheduler' | 'environment', source: string) => {
    const config = JSON.parse(RECORDED_GEAR_CONFIG)
    config[part][0].source = source
    return () => parseConfig(JSON.stringify(config))
  }
  expect(withSource('scheduler', 'override')).toThrow('scheduler[0].source 取值未知：override')
  expect(withSource('environment', 'profile:recording')).toThrow('environment[0].source 取值未知：profile:recording')
})

test('roles accept the correction row that config lists after intake', () => {
  const config = JSON.parse(RECORDED_GEAR_CONFIG)
  config.repos[0].roles.push({ role: 'correction', agent: 'claude', model: 'claude-opus-5-5', effort: 'xhigh', key: 'AGENT_TIER_STRONG', raw: 'claude:claude-opus-5-5:xhigh', source: 'repository' })
  const parsed = parseConfig(JSON.stringify(config))
  expect(parsed.repos[0]?.roles.at(-1)?.role).toBe('correction')
})

test('不配置时自动选择绑定地址并复制 URL，非 SSH 会话打开本机浏览器', async ($, on) => {
  const { calls, clipboard, spawns, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(spawns[0]?.env?.ZIIKOO_SCENE_BIND).toBe('auto')
  expect(spawns[0]?.env?.ZIIKOO_SCENE_PORT).toBe('0')
  expect(clipboard.texts).toContain('http://192.168.99.10:43210/?t=x')
  expect(calls).toContainEqual(['xdg-open', 'http://192.168.99.10:43210/?t=x'])
  expect(toasts).toContain('已复制工坊沙盘 URL：http://192.168.99.10:43210/?t=x')
  await ui.unmount()
})

test('SSH 会话里自动选择绑定地址后只复制 URL，不开本机浏览器', async ($, on) => {
  const { calls, clipboard, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '10.0.0.2 51234 10.0.0.1 22', SSH_TTY: '' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(clipboard.texts).toContain('http://192.168.99.10:43210/?t=x')
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  expect(toasts).toContain('已复制工坊沙盘 URL：http://192.168.99.10:43210/?t=x（SSH 会话，请在远程浏览器粘贴）')
  await ui.press({ key: 'scene' })
  expect(clipboard.texts).toHaveLength(2)
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  await ui.unmount()
})

test('SSH_TTY 会话显式绑定回环地址时也只复制 URL', { options: { bind: '127.0.0.1', port: 4300 } }, async ($, on) => {
  const { calls, clipboard, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '/dev/pts/1' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(clipboard.texts).toContain('http://127.0.0.1:4300/?t=x')
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  expect(toasts).toContain('已复制工坊沙盘 URL：http://127.0.0.1:4300/?t=x（SSH 会话，请在远程浏览器粘贴）')
  await ui.unmount()
})

test('非 SSH 会话显式绑定 nebula1 时也打开广播 URL', { options: { bind: 'nebula1', port: 4300 } }, async ($, on) => {
  const { calls, clipboard } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(clipboard.texts).toContain('http://192.168.99.10:4300/?t=x')
  expect(calls).toContainEqual(['xdg-open', 'http://192.168.99.10:4300/?t=x'])
  await ui.unmount()
})

test('工坊沙盘按钮启动带 token 的 Bun 服务并打开监听 URL', { options: { bind: '127.0.0.1' } }, async ($, on) => {
  const { calls, clipboard, spawns, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(spawns).toHaveLength(1)
  expect(spawns[0]?.argv[0]).toBe('bun')
  expect(spawns[0]?.argv[2]).toMatch(/\/scene\/server\.ts$/)
  expect(spawns[0]?.env?.ZIIKOO_SCENE_TOKEN).toMatch(/^[a-f0-9]{64}$/)
  expect(spawns[0]?.env?.ZIIKOO_SCENE_BIND).toBe('127.0.0.1')
  expect(spawns[0]?.env?.ZIIKOO_SCENE_PORT).toBe('0')
  expect(spawns[0]?.env?.ZIIKOO_SCENE_ACCESS).toBe('token')
  expect(clipboard.texts).toEqual(['http://127.0.0.1:43210/?t=x'])
  expect(clipboard.surfaces).toEqual(['terminal'])
  expect(calls).toContainEqual(['xdg-open', 'http://127.0.0.1:43210/?t=x'])
  expect(toasts.some(text => text.includes('http://127.0.0.1:43210/?t=x'))).toBe(true)
  await ui.press({ key: 'scene' })
  expect(spawns).toHaveLength(1)
  expect(clipboard.texts).toHaveLength(2)
  await ui.unmount()
})

test('工坊服务退出后再次按下会重新 spawn', async ($, on) => {
  const { clipboard, spawns, clock, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  await clock.advance(60_000)
  expect(toasts.some(text => text.includes('退出码 0'))).toBe(true)
  await ui.press({ key: 'scene' })
  expect(spawns).toHaveLength(2)
  expect(clipboard.texts).toEqual(['http://192.168.99.10:43210/?t=x', 'http://192.168.99.10:43210/?t=x'])
  await ui.unmount()
})

test('工坊绑定 nebula1 时复制 URL 且不打开本机浏览器', { options: { bind: 'nebula1', port: 4300 } }, async ($, on) => {
  const { calls, clipboard, spawns, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '/dev/pts/1' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(spawns[0]?.env?.ZIIKOO_SCENE_BIND).toBe('nebula1')
  expect(spawns[0]?.env?.ZIIKOO_SCENE_PORT).toBe('4300')
  expect(clipboard.texts).toContain('http://192.168.99.10:4300/?t=x')
  expect(clipboard.surfaces).toEqual(['terminal'])
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  expect(toasts.some(text => text.includes('已复制') && text.includes('http://192.168.99.10:4300/?t=x'))).toBe(true)
  await ui.press({ key: 'scene' })
  expect(spawns).toHaveLength(1)
  expect(clipboard.texts).toHaveLength(2)
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  await ui.unmount()
})

test('录制的远程绑定 listening 行按原样解析并复制', { options: { bind: 'enp3s0', port: 4300 } }, async ($, on) => {
  const { calls, clipboard, sceneStart, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '10.0.0.2 51234 10.0.0.1 22', SSH_TTY: '' })
  sceneStart.stdout = SAMPLE_SCENE_LISTENING
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(clipboard.texts).toEqual(['http://10.10.10.121:4300/?t=deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef'])
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  expect(toasts.some(text => text.includes('已复制') && text.includes('http://10.10.10.121:4300/?t=deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef'))).toBe(true)
  await ui.unmount()
})

test('工坊 URL 复制失败时显示原因与完整地址', { options: { bind: 'nebula1', port: 4300 } }, async ($, on) => {
  const { clipboard, calls, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '10.0.0.2 51234 10.0.0.1 22', SSH_TTY: '' })
  clipboard.refuse = 'no-clipboard'
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  expect(clipboard.texts).toHaveLength(0)
  expect(toasts.some(text => text.includes('没有可用的剪贴板') && text.includes('http://192.168.99.10:4300/?t=x'))).toBe(true)
  expect(calls.some(argv => argv[0] === 'xdg-open')).toBe(false)
  await ui.unmount()
})

test('工坊服务非零退出时显示 stderr 最后一行', async ($, on) => {
  const { clock, sceneExit, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  sceneExit.code = SAMPLE_SCENE_NO_INTERFACE.exitCode
  sceneExit.stderr = [SAMPLE_SCENE_NO_INTERFACE.stderr.slice(0, 6), SAMPLE_SCENE_NO_INTERFACE.stderr.slice(6)]
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  await clock.advance(60_000)
  expect(toasts.some(text => text.includes('退出码 1') && text.includes('接口 nosuch0 不存在'))).toBe(true)
  await ui.unmount()
})

test('录制的端口占用错误显示 stderr 最后一行', async ($, on) => {
  const { clock, sceneExit, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  sceneExit.code = SAMPLE_SCENE_PORT_IN_USE.exitCode
  sceneExit.stderr = [SAMPLE_SCENE_PORT_IN_USE.stderr]
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  await clock.advance(60_000)
  expect(toasts.some(text => text.includes('退出码 1') && text.includes('端口 4300 被占用'))).toBe(true)
  await ui.unmount()
})

test('录制的非法端口错误显示 stderr 最后一行', async ($, on) => {
  const { clock, sceneExit, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  sceneExit.code = SAMPLE_SCENE_BAD_PORT.exitCode
  sceneExit.stderr = [SAMPLE_SCENE_BAD_PORT.stderr]
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  await clock.advance(60_000)
  expect(toasts.some(text => text.includes('退出码 1') && text.includes('工坊沙盘服务端口必须是 0–65535 的整数，收到 abc'))).toBe(true)
  await ui.unmount()
})

test('工坊服务缺少 token 时 toast 显示 stderr 最后一行', async ($, on) => {
  const { clock, sceneExit, toasts } = engine(on, ran({ stdout: sampleStdout }))
  mock.env(on, { SSH_CONNECTION: '', SSH_TTY: '' })
  sceneExit.code = SAMPLE_SCENE_NO_TOKEN.exitCode
  sceneExit.stderr = [SAMPLE_SCENE_NO_TOKEN.stderr]
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'scene' })
  await clock.advance(60_000)
  expect(toasts.some(text => text.includes('退出码 1') && text.includes('缺少 ZIIKOO_SCENE_TOKEN'))).toBe(true)
  await ui.unmount()
})

test('模型页列出施工档位与样本模型名，可切换仓库', async ($, on) => {
  const { calls } = engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)
  expect(subcommands(calls).sort()).toEqual(['config', 'doctor', 'status'])

  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-models' })

  expect(await exactText(ui, '施工')).toHaveLength(1)
  expect(await exactText(ui, '施工 升档')).toHaveLength(1)
  expect(await exactText(ui, 'gpt-6.1-sol')).toHaveLength(1)
  expect(await exactText(ui, '小票审查')).toHaveLength(0)
  expect((await ui.find({ type: 'Text', text: /打回升档/ }))?.text).toBe('档位 自动挡 · 打回升档 开 · 小票审查 ≤2')

  await ui.select({ key: 'repo', value: 'ziikoo-web' })
  expect(await exactText(ui, '小票审查')).toHaveLength(1)
  expect(await exactText(ui, 'claude-haiku-5-5')).toHaveLength(1)
  await ui.unmount()
})

// doctor gives its own checks five minutes (driver/cmd/driver/doctor.go) and takes about 30 seconds on this host.
test('读 doctor 的超时不短于 doctor 自己的 5 分钟时限', async ($, on) => {
  const { calls, inits } = engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)

  const doctor = subcommands(calls).indexOf('doctor')
  expect(doctor).toBeGreaterThanOrEqual(0)
  expect(inits[doctor]?.timeoutMs ?? 30_000).toBeGreaterThan(5 * 60_000)
})

test('较早发起的 doctor 结果晚到时不覆盖较新的结果', async ($, on) => {
  const { calls, clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    {
      status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }),
      doctor: nth => ran({
        stdout: JSON.stringify({
          ...SAMPLE_DOCTOR,
          checks: { ...SAMPLE_DOCTOR.checks, version: { status: 'ok', reason: nth === 1 ? '较早的检查结果' : '最新的检查结果' } },
        }),
      }),
    },
    { doctor: nth => (nth === 1 ? 1000 : undefined) },
  )
  on('ui.blit', () => ({ value: {} }))
  const opened = $.command.run(runCommand)
  await clock.settle()
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-health' })
  await clock.settle()
  expect(subcommands(calls).filter(sub => sub === 'doctor')).toHaveLength(2)
  expect((await ui.find({ key: 'check-version' }))?.text).toBe('运行版本 通过 最新的检查结果')

  await clock.advance(1000)
  await opened
  expect((await ui.find({ key: 'check-version' }))?.text).toBe('运行版本 通过 最新的检查结果')
  await ui.unmount()
})

test('最新的 doctor 读取失败后不被较早成功的结果覆盖', async ($, on) => {
  const { clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    {
      status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }),
      doctor: nth => (nth === 1 ? ran({ stdout: JSON.stringify(SAMPLE_DOCTOR) }) : ran({ exitCode: 2, stderr: '最新的检查失败' })),
    },
    { doctor: nth => (nth === 1 ? 1000 : undefined) },
  )
  on('ui.blit', () => ({ value: {} }))
  const opened = $.command.run(runCommand)
  await clock.settle()
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-health' })
  await clock.settle()
  expect(await exactText(ui, '最新的检查失败')).toHaveLength(1)

  await clock.advance(1000)
  await opened
  expect(await exactText(ui, '最新的检查失败')).toHaveLength(1)
  expect(await ui.findAll({ key: 'check-version' })).toHaveLength(0)
  await ui.unmount()
})

for (const firstFinishesEarlier of [true, false]) {
  test(`同类读取${firstFinishesEarlier ? '先发先到' : '后发先到'}时加载动画持续到全部完成`, async ($, on) => {
    const { calls, clock } = engine(
      on,
      ran({ stdout: sampleStdout }),
      { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
      { doctor: nth => ((nth === 1) === firstFinishesEarlier ? 1000 : 2000) },
    )
    let blits = 0
    on('ui.blit', () => {
      blits += 1
      return { value: {} }
    })
    const opened = $.command.run(runCommand)
    await clock.settle()
    const ui = await $.ui.mount(PANE)
    const selected = ui.press({ key: 'page-health' })
    await clock.settle()
    expect(subcommands(calls).filter(sub => sub === 'doctor')).toHaveLength(2)

    await clock.advance(1000)
    await clock.settle()
    expect((await ui.findAll({ key: 'spin' })).map(one => one.type)).toEqual(['Raster'])
    expect(await exactText(ui, '正在运行 orca-factory-driver doctor --json …')).toHaveLength(firstFinishesEarlier ? 1 : 0)
    const previousBlits = blits
    await clock.advance(100)
    expect(blits).toBeGreaterThan(previousBlits)

    await clock.advance(1000)
    await Promise.all([opened, selected])
    expect(await ui.findAll({ key: 'spin' })).toHaveLength(0)
    await ui.unmount()
  })
}

test('模型页列出交叉复审角色及其来源键', async ($, on) => {
  engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-models' })

  expect(await exactText(ui, '交叉复审')).toHaveLength(1)
  expect(await exactText(ui, 'AGENT_ROLE_SECOND_REVIEWER_CMD')).toHaveLength(1)
  await ui.unmount()
})

test('调度页按用途分组，值带单位，只高亮 driver.toml 改过的项', async ($, on) => {
  engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-scheduler' })

  for (const group of ['并发与限速', 'GitHub', 'Orca 与执行器', '账本']) {
    expect(await exactText(ui, group)).toHaveLength(1)
  }
  const row = async (key: string) => (await ui.find({ key: `setting-${key}` }))?.text
  expect(await row('max_in_flight')).toBe('同时运行的票最多 4 张driver.tomlmax_in_flight')
  expect(await row('token_bucket.refill_per_second')).toBe('领票补充速度每秒 0.5 次默认token_bucket.refill_per_second')
  expect(await row('github.http_timeout')).toBe('请求超时30 秒默认github.http_timeout')
  expect(await row('orca.worker_start_wait')).toBe('worker 就绪等待1 分钟 30 秒driver.tomlorca.worker_start_wait')
  expect(await row('ledger.flush_interval')).toBe('用量账本写回每 100 毫秒默认ledger.flush_interval')
  expect((await exactText(ui, 'driver.toml')).map(one => one.props.color)).toEqual(['suggestion', 'suggestion', 'suggestion'])
  expect((await exactText(ui, '同时运行的票')).map(one => one.props.dimColor)).toEqual([false])
  expect((await exactText(ui, '默认')).map(one => one.props.dimColor)).toEqual([true, true, true, true, true])
  await ui.unmount()
})

test('环境页 secret 项只显示已设置，样本里没有可泄露的值', async ($, on) => {
  const secrets = SAMPLE_CONFIG.environment.filter(entry => 'secret' in entry)
  expect(secrets).toHaveLength(3)
  expect(secrets.filter(entry => 'value' in entry)).toHaveLength(0)

  engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-environment' })

  expect((await ui.find({ key: 'env-AGENT_FEISHU_APP_SECRET' }))?.text).toBe('AGENT_FEISHU_APP_SECRET已设置')
  expect((await ui.find({ key: 'env-GITHUB_TOKEN' }))?.text).toBe('GITHUB_TOKEN未设置')
  expect((await ui.find({ key: 'env-gh' }))?.text).toBe('gh/usr/bin/gh')
  expect((await ui.find({ key: 'env-HTTPS_PROXY' }))?.text).toBe('HTTPS_PROXYhttp://127.0.0.1:7890')
  await ui.unmount()
})

test('config 非零退出时渲染失败状态与 stderr 摘要', async ($, on) => {
  engine(on, ran({ exitCode: 2, stderr: 'unknown command "config" for "orca-factory-driver"\nRun --help for usage.' }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await ui.find({ type: 'Text', text: /取数失败/ }))?.text).toBe('取数失败（退出码 2）')
  expect((await ui.find({ type: 'Text', text: /unknown command/ }))?.text).toBe(
    'unknown command "config" for "orca-factory-driver"',
  )
  expect((await exactText(ui, 'r 重试')).map(one => one.props.dimColor)).toEqual([true])
  await ui.unmount()
})

test('schema 不对时进入失败状态并给出原因', async ($, on) => {
  engine(on, ran({ stdout: JSON.stringify({ ...SAMPLE_CONFIG, schema: 'driver-config-v2' }) }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await ui.find({ type: 'Text', text: /schema/ }))?.text).toBe('schema 不是 driver-config-v1：driver-config-v2')
  await ui.unmount()
})

test('未知调度键时进入失败状态', async ($, on) => {
  const scheduler = [...SAMPLE_CONFIG.scheduler, { key: 'scheduler.new_knob', value: '1', source: 'default', set: true }]
  engine(on, ran({ stdout: JSON.stringify({ ...SAMPLE_CONFIG, scheduler }) }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await ui.find({ type: 'Text', text: /取值未知/ }))?.text).toBe('scheduler[8].key 取值未知：scheduler.new_knob')
  await ui.unmount()
})

// The whole row is one button, its columns padded by display width: id 9, track 6 segments, stage 14, age 12.
const OF1_ROW = ['OF-1     ', '●━━━━━●━━━━━◉─────○─────○─────○     ', 'gate          ', '4 分钟      '].join('')

const runtimeEngine = (on: On, status: unknown = SAMPLE_STATUS, doctor: unknown = SAMPLE_DOCTOR) =>
  engine(on, ran({ stdout: sampleStdout }), {
    status: ran({ stdout: JSON.stringify(status) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(doctor) }),
  })

test('流水线页按项目画阶段轨道，没配部署的仓库没有部署点', async ($, on) => {
  const { calls } = runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect(subcommands(calls).sort()).toEqual(['config', 'doctor', 'status'])

  const row = async (id: string) => (await ui.find({ key: `ticket-${id}` }))?.text
  expect(await row('OF-1')).toBe(OF1_ROW)
  expect(await row('OF-3')).toBe(['OF-3     ', '●━━━━━●━━━━━●━━━━━●━━━━━●━━━━━◉     ', 'smoke         ', '2 小时 5 分 '].join(''))
  expect(await row('ZW-7')).toBe(['ZW-7     ', '●━━━━━◉─────○─────○─────○           ', 'worker 运行中 ', '30 秒       '].join(''))
  expect((await exactText(ui, '◉')).map(one => one.props.color)).toEqual(['suggestion', 'warning', 'suggestion', 'suggestion', 'warning'])
  expect((await exactText(ui, '写 correction ')).map(one => one.props.color)).toEqual(['warning'])

  expect((await ui.find({ type: 'Text', text: /^在途/ }))?.text).toBe('在途 4   部署屏障 1   待领 0   依赖等待 1')
  expect((await exactText(ui, '快照 8 秒前')).map(one => one.props.dimColor)).toEqual([true])
  expect(await exactText(ui, '流水线冒烟（OF）')).toHaveLength(1)
  expect(await exactText(ui, '↳ 部署 · smoke-intent · abc1234')).toHaveLength(1)
  expect((await exactText(ui, '↳ blocked by ZW-7')).map(one => one.props.color)).toEqual(['warning'])
  expect(await exactText(ui, '空闲')).toHaveLength(1)
  await ui.unmount()
})

test('空闲项目写下次巡检约多久后，时间已过写即将巡检', async ($, on) => {
  const { clock } = runtimeEngine(on, { ...SAMPLE_STATUS, nextScanAt: '2026-10-27T12:02:30Z' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect(await exactText(ui, '空闲 · 下次巡检约 2 分钟后')).toHaveLength(1)

  await clock.advance(180_000)
  await clock.settle()
  expect(await exactText(ui, '空闲 · 即将巡检')).toHaveLength(1)
  await ui.unmount()
})

test('旧版本存下的 status 按初始值读，新读取完成前不画旧快照', async ($, on) => {
  const RUNTIME = { plugin: 'ziikoo-driver', key: 'runtime' } as const
  const old = { kind: 'ready', value: { state: 'ok', generatedAt: NOW, tickets: [] }, fetchedAt: NOW }
  let stored: { value: unknown; version: number } = { value: { shape: 'runtime-1', value: old }, version: 1 }
  on('state.get', RUNTIME, () => ({ value: stored }))
  on('state.set', RUNTIME, (_, e) => {
    if (e.ifVersion !== undefined && e.ifVersion !== stored.version) return { value: { isSet: false, version: stored.version } }
    stored = { value: e.value, version: stored.version + 1 }
    return { value: { isSet: true, version: stored.version } }
  })
  const { clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
    { status: 5_000 },
  )
  on('ui.blit', () => ({ value: {} }))
  const opened = $.command.run(runCommand)
  await clock.settle()
  const ui = await $.ui.mount(PANE)
  expect(await exactText(ui, '正在读取 orca-factory-driver status --json …')).toHaveLength(1)

  await clock.advance(5_000)
  await opened
  expect((await ui.find({ key: 'pipeline-OF-1' }))?.text).toBe(OF1_ROW)
  await ui.unmount()
})

test('流水线页每个项目一个区块，需要处理的徽标画成标签', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await exactText(ui, 'orca-factory')).map(one => one.props.bold)).toEqual([true])
  expect((await exactText(ui, 'ziikoo-web')).map(one => one.props.bold)).toEqual([true])
  const chip = (one: FoundElement) => [one.props.backgroundColor, one.props.color]
  expect((await exactText(ui, ' 在 feat/login ')).map(chip)).toEqual([['warning', 'inverseText']])
  expect((await exactText(ui, ' core 待同步 #12 ')).map(chip)).toEqual([['warning', 'inverseText']])
  expect((await exactText(ui, ' 落后 2 ')).map(chip)).toEqual([['warning', 'inverseText']])
  expect((await exactText(ui, ' 未提交改动 ')).map(chip)).toEqual([['warning', 'inverseText']])
  expect((await exactText(ui, ' main ✓ ')).map(one => [one.props.backgroundColor, one.props.dimColor])).toEqual([
    [undefined, true],
    [undefined, true],
  ])
  await ui.unmount()
})

test('轨道每段宽度随面板伸缩，放不下时退回纯文字', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const at = async (bodyColumns: number) => {
    const ui = await $.ui.mount({ ...PANE, props: { ...PANE.props, bodyColumns } })
    const seen = {
      row: (await ui.find({ key: 'pipeline-OF-1' }))?.text,
      full: (await exactText(ui, '施工')).length,
      short: (await exactText(ui, '施')).length,
      here: (await exactText(ui, '◉')).length,
    }
    await ui.unmount()
    return seen
  }

  expect(await at(100)).toEqual({ row: OF1_ROW, full: 1, short: 0, here: 5 })
  expect(await at(57)).toEqual({ row: ['OF-1     ', '●━━●━━◉──○──○──○  ', 'gate          ', '4 分钟      '].join(''), full: 0, short: 1, here: 5 })
  expect(await at(52)).toEqual({ row: ['OF-1     ', '●━●━◉─○─○─○ ', 'gate          ', '4 分钟      '].join(''), full: 0, short: 1, here: 5 })
  expect(await at(40)).toEqual({ row: ['OF-1     ', 'gate          ', '4 分钟      '].join(''), full: 0, short: 0, here: 0 })
})

test('头部第二行显示服务状态与构建短 sha', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-models' })

  expect((await exactText(ui, '●')).map(one => one.props.color)).toEqual(['success'])
  expect(await exactText(ui, 'active')).toHaveLength(1)
  expect(await exactText(ui, 'orca-factory-driver')).toHaveLength(0)
  expect(await exactText(ui, '· 006396a')).toHaveLength(1)
  await ui.unmount()
})

test('读取进行中时头部画加载动画，每 100 毫秒换帧，读完后消失', async ($, on) => {
  const { clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
    { doctor: 1000 },
  )
  const blits: unknown[] = []
  on('ui.blit', (_, e) => {
    blits.push(e)
    return { value: {} }
  })
  const opened = $.command.run(runCommand)
  await clock.settle()
  const ui = await $.ui.mount(PANE)
  expect((await ui.findAll({ key: 'spin' })).map(one => one.type)).toEqual(['Raster'])

  await clock.advance(100)
  expect(blits).toEqual([{ requestId: 'ziikoo-driver', key: 'spin', cells: 'GSgAAAAAAAEAAAAB' }])

  await clock.advance(1000)
  await opened
  expect(await ui.findAll({ key: 'spin' })).toHaveLength(0)
  expect((await ui.find({ key: 'refresh' }))?.type).toBe('Button')
  await ui.unmount()
})

test('加载动画画不上去时计时器自己停下', async ($, on) => {
  const { clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
    { doctor: 1000 },
  )
  let blits = 0
  on('ui.blit', () => {
    blits += 1
    return { value: { deny: 'not mounted' } }
  })
  const opened = $.command.run(runCommand)
  await clock.settle()
  await clock.advance(500)
  expect(blits).toBe(1)

  await clock.advance(500)
  await opened
})

test('趋势行按分钟取最大在途数，画近 30 分钟', async ($, on) => {
  // Each 61 seconds on the models page holds two background reads at 30 and 60 seconds, then the read on return.
  const inFlight = [1, 4, 4, 4, 2, 2, 2]
  const { clock } = engine(on, ran({ stdout: sampleStdout }), {
    status: nth => ran({ stdout: JSON.stringify({ ...SAMPLE_STATUS, tickets: SAMPLE_STATUS.tickets.slice(0, inFlight[nth - 1]) }) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
  })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect((await ui.find({ key: 'trend' }))?.text).toBe(`趋势${'·'.repeat(29)}█近 30 分钟`)
  expect((await exactText(ui, '·'.repeat(29))).map(one => one.props.dimColor)).toEqual([true])
  expect((await exactText(ui, '█')).map(one => one.props.color)).toEqual(['suggestion'])

  for (const _ of [1, 2]) {
    await ui.press({ key: 'page-models' })
    await clock.advance(61_000)
    await ui.press({ key: 'page-pipeline' })
  }
  expect((await ui.find({ type: 'Text', text: /^在途/ }))?.text).toBe('在途 2   部署屏障 0   待领 0')
  expect((await ui.find({ key: 'trend' }))?.text).toBe(`趋势${'·'.repeat(27)}▃█▅近 30 分钟`)
  await ui.unmount()
})

test('快照过期时警告；流水线页每 10 秒重新读取 status，离开后停止', async ($, on) => {
  const { calls, clock } = runtimeEngine(on, { ...SAMPLE_STATUS, state: 'stale', generatedAt: '2026-10-27T11:54:00Z' })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect((await exactText(ui, '快照 6 分钟前 · 已过期')).map(one => one.props.color)).toEqual(['warning'])

  const statusReads = () => subcommands(calls).filter(one => one === 'status').length
  expect(statusReads()).toBe(1)
  await clock.advance(10_000)
  await clock.settle()
  expect(statusReads()).toBe(2)

  await ui.press({ key: 'page-models' })
  await clock.advance(10_000)
  await clock.settle()
  expect(statusReads()).toBe(2)
  await ui.unmount()
})

test('打开面板默认在流水线页，页签分运行与配置两组', async ($, on) => {
  const { calls } = runtimeEngine(on)
  await $.command.run(runCommand)
  expect(subcommands(calls).sort()).toEqual(['config', 'doctor', 'status'])

  const ui = await $.ui.mount(PANE)
  expect((await ui.find({ key: 'pipeline-OF-1' }))?.text).toBe(OF1_ROW)
  expect((await exactText(ui, '运行')).map(one => [one.props.bold, one.props.dimColor])).toEqual([[true, false]])
  expect((await exactText(ui, '配置')).map(one => [one.props.bold, one.props.dimColor])).toEqual([[false, true]])

  await ui.press({ key: 'page-models' })
  expect((await exactText(ui, '运行')).map(one => [one.props.bold, one.props.dimColor])).toEqual([[false, true]])
  expect((await exactText(ui, '配置')).map(one => [one.props.bold, one.props.dimColor])).toEqual([[true, false]])
  await ui.unmount()
})

test('健康页逐项列出 doctor 检查，不再显示工厂目录与纳管仓库', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-health' })

  expect(await exactText(ui, '006396a')).toHaveLength(1)
  expect((await exactText(ui, 'active')).map(one => one.props.color)).toEqual([undefined, 'success'])
  expect(await exactText(ui, 'doctor 检查')).toHaveLength(1)
  expect((await ui.find({ key: 'check-version' }))?.text).toBe('运行版本 通过 运行版本与 factory origin/main 一致')
  expect((await ui.find({ key: 'check-checkouts' }))?.text).toBe('项目检出 注意 ziikoo-web 检出在 feat/login，不在 main；ansible 有未提交改动')
  expect((await ui.find({ key: 'check-sync_prs' }))?.text).toBe('core 同步 注意 ansible #12 待合并')
  expect((await exactText(ui, ' 注意 ')).map(one => [one.props.backgroundColor, one.props.color])).toEqual([
    ['warning', 'inverseText'],
    ['warning', 'inverseText'],
  ])
  expect((await exactText(ui, ' 通过 ')).map(one => one.props.dimColor)).toEqual([true])
  expect(await exactText(ui, 'driver.toml 的 scheduler.resume_fraction 不被识别，不生效')).toHaveLength(1)
  expect(await exactText(ui, '工厂目录')).toHaveLength(0)
  expect(await exactText(ui, '纳管仓库')).toHaveLength(0)
  await ui.unmount()
})

test('项目发现失败时健康页照常列检查，徽标显示检出与 core 未知', async ($, on) => {
  const unprobed = { status: 'unknown', reason: '项目发现失败，无法列出已接管项目' }
  runtimeEngine(on, SAMPLE_STATUS, {
    checks: { checkouts: unprobed, ledger: unprobed, sync_prs: unprobed, version: SAMPLE_DOCTOR.checks.version },
    errors: ['checkouts: 项目发现失败，无法列出已接管项目'],
  })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await exactText(ui, ' 检出未知 ')).map(one => one.props.backgroundColor)).toEqual(['warning', 'warning', 'warning'])
  expect((await exactText(ui, ' core 未知 ')).map(one => one.props.backgroundColor)).toEqual(['warning', 'warning', 'warning'])

  await ui.press({ key: 'page-health' })
  expect((await ui.find({ key: 'check-checkouts' }))?.text).toBe('项目检出 未知 项目发现失败，无法列出已接管项目')
  expect((await ui.find({ key: 'check-version' }))?.text).toBe('运行版本 通过 运行版本与 factory origin/main 一致')
  expect((await exactText(ui, ' 未知 ')).map(one => one.props.backgroundColor)).toEqual(['warning', 'warning', 'warning'])
  await ui.unmount()
})

test('健康页也每 10 秒重新读取 status', async ($, on) => {
  const { calls, clock } = runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-health' })
  expect(await exactText(ui, '快照 8 秒前')).toHaveLength(1)

  const statusReads = () => subcommands(calls).filter(one => one === 'status').length
  const before = statusReads()
  await clock.advance(10_000)
  await clock.settle()
  expect(statusReads()).toBe(before + 1)
  await ui.unmount()
})

test('记住的页是健康页时，打开面板读取 config、status、doctor', async ($, on) => {
  on('state.get', { plugin: 'ziikoo-driver', key: 'page' }, () => ({
    value: { value: { shape: 'page-2', value: 'health' }, version: 1 },
  }))
  const { calls } = runtimeEngine(on)
  await $.command.run(runCommand)
  expect(subcommands(calls).sort()).toEqual(['config', 'doctor', 'status'])
})

test('健康页的检查按文档顺序排列，不按键名', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-health' })

  const labels = new Set(['运行版本', '项目检出', 'core 同步'])
  const shown = (await ui.findAll({ type: 'Text' })).map(one => one.text).filter(text => labels.has(text))
  expect(shown).toEqual(['运行版本', '项目检出', 'core 同步'])
  await ui.unmount()
})

test('环境页最上面是工厂目录', async ($, on) => {
  engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-environment' })

  expect(await exactText(ui, '工厂目录')).toHaveLength(1)
  expect(await exactText(ui, '/home/laoxu/github/orca-factory')).toHaveLength(1)
  await ui.unmount()
})

test('右上角在配置组显示 config 取数时间，在运行组显示快照新鲜度', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect(await ui.findAll({ type: 'Text', text: /^取数于/ })).toHaveLength(0)

  await ui.press({ key: 'page-scheduler' })
  const fetched = await ui.findAll({ type: 'Text', text: /^取数于/ })
  expect(fetched.map(one => one.props.dimColor)).toEqual([true])
  expect(fetched[0]?.text).toMatch(/^取数于 \d{2}:\d{2}:\d{2}$/)
  expect(await exactText(ui, '快照 8 秒前')).toHaveLength(0)
  await ui.unmount()
})

test('旧版本存下的概览页按初始值读，打开后在流水线页', async ($, on) => {
  on('state.get', { plugin: 'ziikoo-driver', key: 'page' }, () => ({
    value: { value: { shape: 'page-1', value: 'overview' }, version: 1 },
  }))
  runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await ui.find({ key: 'pipeline-OF-1' }))?.text).toBe(OF1_ROW)
  await ui.unmount()
})

test('徽标放得下时画在框线上，放不下时退回框内第一行', async ($, on) => {
  runtimeEngine(on)
  await $.command.run(runCommand)
  const at = async (bodyColumns: number) => {
    const ui = await $.ui.mount({ ...PANE, props: { ...PANE.props, bodyColumns } })
    const edge = async (name: string) => {
      const found = await ui.find({ key: `edge-${name}` })
      return found && { text: found.text, position: found.props.position, top: found.props.top, right: found.props.right }
    }
    const seen = {
      edge: { factory: await edge('orca-factory'), ansible: await edge('ansible') },
      inside: (await ui.find({ key: 'badges-ansible' }))?.text,
    }
    await ui.unmount()
    return seen
  }

  const factory = { text: ' main ✓  core ✓ ', position: 'absolute', top: 0, right: 2 }
  expect(await at(100)).toEqual({
    edge: { factory, ansible: { text: ' main ✓  落后 2   未提交改动   core 待同步 #12 ', position: 'absolute', top: 0, right: 2 } },
    inside: ' main ✓  落后 2   未提交改动   core 待同步 #12 ',
  })
  expect(await at(52)).toEqual({
    edge: { factory, ansible: undefined },
    inside: ' main ✓  落后 2   未提交改动   core 待同步 #12 ',
  })
})

test('stale health is not shown as current', async ($, on) => {
  const HEALTH = { plugin: 'ziikoo-driver', key: 'health' } as const
  let stored: { value: unknown; version: number } = {
    value: {
      shape: 'health-2',
      value: {
        kind: 'ready',
        fetchedAt: NOW - 86_400_000,
        value: {
          checkouts: [{ path: '/home/laoxu/ansible', branch: 'main', clean: true, behind: 0 }],
          syncPrs: [{ project: 'ansible', number: 99 }],
          checks: [{ id: 'sync_prs', status: 'warn', reason: 'ansible #99 待合并' }],
        },
      },
    },
    version: 1,
  }
  on('state.get', HEALTH, () => ({ value: stored }))
  on('state.set', HEALTH, (_, e) => {
    if (e.ifVersion !== undefined && e.ifVersion !== stored.version) return { value: { isSet: false, version: stored.version } }
    stored = { value: e.value, version: stored.version + 1 }
    return { value: { isSet: true, version: stored.version } }
  })
  const { clock, clipboard } = engine(
    on,
    ran({ stdout: sampleStdout }),
    { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
    { doctor: 1000 },
  )
  on('ui.blit', () => ({ value: {} }))
  const opened = $.command.run(runCommand)
  await clock.settle()
  const ui = await $.ui.mount(PANE)
  expect((await ui.find({ key: 'badges-ansible' }))?.text).not.toContain('待同步 #99')
  expect((await ui.find({ key: 'badges-ansible' }))?.text).toBe(' 检查中… ')
  await ui.press({ key: 'copy' })
  expect(clipboard.texts[0]).toContain('ansible（AN）：检查中…')
  expect(clipboard.texts[0]).not.toContain('待同步 #99')

  await clock.advance(1000)
  await opened
  expect((await ui.find({ key: 'badges-ansible' }))?.text).toBe(' main ✓  落后 2   未提交改动   core 待同步 #12 ')
  await ui.unmount()
})

test('读取中的徽标是框线上的灰字「检查中…」', async ($, on) => {
  const { clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
    { doctor: 1000 },
  )
  on('ui.blit', () => ({ value: {} }))
  const opened = $.command.run(runCommand)
  await clock.settle()
  const ui = await $.ui.mount(PANE)
  expect((await ui.find({ key: 'edge-orca-factory' }))?.text).toBe(' 检查中… ')
  expect((await exactText(ui, ' 检查中… ')).map(one => one.props.dimColor)).toEqual([true, true, true])

  await clock.advance(1000)
  await opened
  expect(await exactText(ui, ' 检查中… ')).toHaveLength(0)
  expect((await ui.find({ key: 'edge-orca-factory' }))?.text).toBe(' main ✓  core ✓ ')
  await ui.unmount()
})

test('调度页窄到原键名不足 14 列时整格不画', async ($, on) => {
  engine(on, ran({ stdout: sampleStdout }))
  await $.command.run(runCommand)
  const row = async (bodyColumns: number) => {
    const ui = await $.ui.mount({ ...PANE, props: { ...PANE.props, bodyColumns } })
    await ui.press({ key: 'page-scheduler' })
    const text = (await ui.find({ key: 'setting-max_in_flight' }))?.text
    await ui.unmount()
    return text
  }

  expect(await row(52)).toBe('同时运行的票最多 4 张driver.toml')
  expect(await row(100)).toBe('同时运行的票最多 4 张driver.tomlmax_in_flight')
})

test('上次中断留下的读取种类在同类读取完成后清除', async ($, on) => {
  const BUSY = { plugin: 'ziikoo-driver', key: 'busy' } as const
  let stored: { value: unknown; version: number } = { value: { shape: 'busy-1', value: ['doctor'] }, version: 1 }
  on('state.get', BUSY, () => ({ value: stored }))
  on('state.set', BUSY, (_, e) => {
    if (e.ifVersion !== undefined && e.ifVersion !== stored.version) return { value: { isSet: false, version: stored.version } }
    stored = { value: e.value, version: stored.version + 1 }
    return { value: { isSet: true, version: stored.version } }
  })
  runtimeEngine(on)
  const ui = await $.ui.mount(PANE)
  expect((await ui.findAll({ key: 'spin' })).map(one => one.type)).toEqual(['Raster'])

  await $.command.run(runCommand)
  expect(await ui.findAll({ key: 'spin' })).toHaveLength(0)
  expect((await ui.find({ key: 'refresh' }))?.type).toBe('Button')
  await ui.unmount()
})

const logsEngine = (on: On, status: unknown = SAMPLE_STATUS) =>
  engine(on, ran({ stdout: sampleStdout }), {
    status: ran({ stdout: JSON.stringify(status) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
    bash: ran({ stdout: SAMPLE_LOGS }),
  })

type Drawing = { findAll: (q: { type: string }) => Promise<FoundElement[]> }

const timelineRows = async (ui: Drawing) =>
  (await ui.findAll({ type: 'Box' })).filter(one => one.key?.startsWith('timeline-')).map(one => one.text)

const ticketRows = async (ui: Drawing) =>
  (await ui.findAll({ type: 'Box' })).filter(one => one.key?.startsWith('pipeline-')).map(one => one.key)

const HELP = {
  list: '↑↓ 选择 · ⏎ 详情 · f 筛选 · r 刷新 · c 复制 · 1–5 切页 · Esc 回到输入框 · d 工坊沙盘',
  detail: 'q 返回 · r 刷新 · c 复制 · 1–5 切页 · Esc 回到输入框 · d 工坊沙盘',
  environment: 'f 筛选 · r 刷新 · c 复制 · 1–5 切页 · Esc 回到输入框 · d 工坊沙盘',
  other: 'r 刷新 · c 复制 · 1–5 切页 · Tab/↑↓ 移动 · Esc 回到输入框 · d 工坊沙盘',
}

test('按下票号进入详情，时间线按执行器日志列出中文事件', async ($, on) => {
  const { calls } = logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect(await ticketRows(ui)).toEqual(['pipeline-OF-1', 'pipeline-OF-2', 'pipeline-OF-3', 'pipeline-ZW-7', 'pipeline-ZW-8'])

  await ui.press({ key: 'ticket-OF-1' })
  expect(await ticketRows(ui)).toEqual([])
  expect((await ui.find({ key: 'detail-back' }))?.props.hotkey).toBe('q')
  expect(await exactText(ui, 'OF-1')).toHaveLength(1)
  expect(await exactText(ui, ' 流水线冒烟（OF）')).toHaveLength(1)
  expect((await exactText(ui, 'gate')).map(one => one.props.color)).toEqual(['suggestion'])
  expect(await exactText(ui, '4 分钟')).toHaveLength(1)
  expect(await exactText(ui, '执行器')).toHaveLength(1)
  expect(await exactText(ui, 'orca-factory')).toHaveLength(1)

  const rows = await timelineRows(ui)
  expect(rows.map(row => row.slice(8))).toEqual([
    '执行器启动',
    '认领',
    'worker 失败',
    'correction 已写好',
    'worker 完成',
    '分支检查通过',
    'gate 通过',
    '审查通过',
    '开 PR',
    '进入排队合并',
    '执行器退出',
  ])
  for (const row of rows) expect(row.slice(0, 8)).toMatch(/^\d{2}:\d{2}:\d{2}$/)
  expect((await exactText(ui, 'worker 失败')).map(one => one.props.color)).toEqual(['warning'])
  expect((await exactText(ui, '认领')).map(one => one.props.color)).toEqual([undefined])
  expect(await exactText(ui, '最近异常')).toHaveLength(0)

  const logs = calls.filter(argv => argv[0] === 'bash')
  expect(logs).toHaveLength(1)
  expect(logs[0]?.at(-1)).toBe('OF-1')
  expect(logs[0]?.[2]).toContain('orca-factory-driver logs "$1" --json')
  expect(logs[0]?.[2]).not.toContain('OF-1')
  await ui.unmount()
})

const issueRows = async (ui: Drawing) =>
  (await ui.findAll({ type: 'Box' })).filter(one => one.key?.startsWith('issue-')).map(one => one.text)

test('时间线下的最近异常框按时间列出最近 5 条失败命令、出错步骤与打回，同一次失败的命令与步骤合成一行', async ($, on) => {
  timelineEngine(on, ran({ stdout: SAMPLE_LOGS + SAMPLE_ISSUE_LOGS }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })

  expect(await exactText(ui, '最近异常')).toHaveLength(1)
  const rows = await issueRows(ui)
  expect(rows.map(row => row.slice(8))).toEqual([
    'orca 超时',
    'gate 出错',
    'reviewer 出错 结论 red',
    '打回：reviewer red functions/api/v1/_admin-routes.js:155',
    'open-pr 出错 gh 退出码 1：pull request create failed: GraphQL: No commits between main and feat',
  ])
  for (const row of rows) expect(row.slice(0, 8)).toMatch(/^\d{2}:\d{2}:\d{2}$/)
  expect((await exactText(ui, 'orca 超时')).map(one => one.props.color)).toEqual(['error'])
  expect((await exactText(ui, '打回：reviewer red')).map(one => one.props.color)).toEqual(['warning'])
  expect(await timelineRows(ui)).toHaveLength(11)
  await ui.unmount()
})

test('stderr 带控制字符时面板照常渲染', async ($, on) => {
  timelineEngine(on, ran({ stdout: SAMPLE_CONTROL_LOGS }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })

  expect((await issueRows(ui)).map(row => row.slice(8))).toEqual([
    'git 退出码 1 fatal: denied',
    '打回：worker failed blocked subject',
    '转二线：gate red check',
  ])
  expect((await timelineRows(ui)).map(row => row.slice(8))).toEqual(['worker → failed'])
  await ui.unmount()
})

test('录制日志带 ANSI 时面板照常渲染', async ($, on) => {
  expect(SAMPLE_RECORDED_ANSI_LOGS).toContain('\\u001b[')
  timelineEngine(on, ran({ stdout: SAMPLE_RECORDED_ANSI_LOGS }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })

  expect((await issueRows(ui)).map(row => row.slice(8))).toEqual([
    'gh 退出码 1 You are not logged into any GitHub hosts. To log in, run: gh auth login',
  ])
  await ui.unmount()
})

test('worker 报告失败的打回与转二线，最近异常的补充是报告 subject，没有 subject 时是 evidence', async ($, on) => {
  const line = (time: string, fields: Record<string, string>) =>
    JSON.stringify({ time: `2026-10-27T${time}+08:00`, level: 'INFO', component: 'executor', repo: 'orca-factory', ticket: 'OF-1', ...fields })
  const logs = [
    line('21:00:00.1', { msg: 'correction', reason: 'worker failed', worker_subject: 'ZY-333 blocked: same-origin guard outside SCOPE', fail_summary: 'FAIL: approach=head=4d1a17e files=a.js | reason=worker failed | evidence=worker_done outcome=failed' }),
    line('21:01:00.1', { msg: 'correction', reason: 'gate red', fail_summary: 'FAIL: approach=head=4d1a17e files=a.js | reason=gate red | evidence=check_shell' }),
    line('21:02:00.1', { msg: 'correction', reason: 'merge conflict', fail_summary: '' }),
    line('21:03:00.1', { msg: 'resolver handoff', reason: 'correction exhausted: worker failed', worker_subject: 'ZY-333 blocked: Change 4 需要扩大 SCOPE', evidence: 'worker 运行中' }),
    line('21:04:00.1', { msg: 'resolver handoff', reason: 'correction exhausted: gate red', evidence: 'gate' }),
  ].join('\n')
  timelineEngine(on, ran({ stdout: logs }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })

  expect((await issueRows(ui)).map(row => row.slice(8))).toEqual([
    '打回：worker failed ZY-333 blocked: same-origin guard outside SCOPE',
    '打回：gate red check_shell',
    '打回：merge conflict',
    '转二线：correction exhausted: worker failed ZY-333 blocked: Change 4 需要扩大 SCOPE',
    '转二线：correction exhausted: gate red gate',
  ])
  await ui.unmount()
})

test('旧版本存下的时间线按初始值读，详情显示正在读取', async ($, on) => {
  on('state.get', { plugin: 'ziikoo-driver', key: 'detail' }, () => ({
    value: { value: { shape: 'detail-1', value: 'OF-1' }, version: 1 },
  }))
  const TIMELINE = { plugin: 'ziikoo-driver', key: 'timeline' } as const
  const old = { kind: 'ready', value: { id: 'OF-1', entries: [{ at: NOW, label: '旧条目' }] }, fetchedAt: NOW }
  on('state.get', TIMELINE, () => ({ value: { value: { shape: 'timeline-1', value: old }, version: 1 } }))
  on('state.set', TIMELINE, () => ({ value: { isSet: true, version: 2 } }))
  timelineEngine(on, ran({ stdout: SAMPLE_ISSUE_LOGS }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect(await exactText(ui, '正在读取 orca-factory-driver logs OF-1 …')).toHaveLength(1)
  expect(await exactText(ui, '旧条目')).toHaveLength(0)
  await ui.unmount()
})

test('详情里按返回或 q 回到列表，切页再回来也是列表', async ($, on) => {
  logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  await ui.press({ key: 'ticket-OF-2' })
  expect(await ticketRows(ui)).toEqual([])
  await ui.press({ key: 'detail-back' })
  expect((await ticketRows(ui)).length).toBe(5)
  expect(await ui.findAll({ key: 'detail-back' })).toHaveLength(0)

  await ui.press({ key: 'ticket-ZW-8' })
  expect((await ui.find({ key: 'detail-back' }))?.type).toBe('Button')
  await ui.press({ key: 'page-models' })
  await ui.press({ key: 'page-pipeline' })
  expect((await ticketRows(ui)).length).toBe(5)
  expect(await ui.findAll({ key: 'detail-back' })).toHaveLength(0)
  await ui.unmount()
})

test('详情里按 r 重新读取时间线', async ($, on) => {
  const { calls } = logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })
  await ui.press({ key: 'refresh' })
  expect(calls.filter(argv => argv[0] === 'bash').map(argv => argv.at(-1))).toEqual(['OF-1', 'OF-1'])
  await ui.unmount()
})

test('不在在途列表的票照常显示时间线；超过 15 条时折叠更早的', async ($, on) => {
  const lines = SAMPLE_LOGS.trim().split('\n')
  const many = Array.from({ length: 20 }, (_, i) =>
    JSON.stringify({ time: `2026-10-27T20:${String(10 + i).padStart(2, '0')}:00+08:00`, msg: 'transition', event: 'tick', from: 'gate', to: 'gate' }),
  )
  engine(on, ran({ stdout: sampleStdout }), {
    status: nth => ran({ stdout: JSON.stringify(nth === 1 ? SAMPLE_STATUS : { ...SAMPLE_STATUS, tickets: [] }) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
    bash: ran({ stdout: [...many, ...lines.slice(0, 2)].join('\n') }),
  })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })
  await ui.press({ key: 'refresh' })

  expect((await exactText(ui, '已不在在途列表')).map(one => one.props.dimColor)).toEqual([true])
  expect((await exactText(ui, '更早 6 条')).map(one => one.props.dimColor)).toEqual([true])
  const rows = await timelineRows(ui)
  expect(rows).toHaveLength(15)
  expect(rows.at(-1)?.slice(8)).toBe('执行器启动')
  expect(rows[0]?.slice(8)).toBe('定时检查')
  await ui.unmount()
})

const timelineEngine = (on: On, bash: ProcessRunResult) =>
  engine(on, ran({ stdout: sampleStdout }), {
    status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
    bash,
  })

test('脚本成功且没有输出时说明没有执行器日志', async ($, on) => {
  timelineEngine(on, ran({ exitCode: 0 }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })
  expect((await exactText(ui, '没有执行器日志')).map(one => one.props.dimColor)).toEqual([true])
  expect(await ui.findAll({ type: 'Text', text: /取数失败/ })).toHaveLength(0)
  await ui.unmount()
})

test('driver logs 失败时详情显示失败视图，不写没有执行器日志', async ($, on) => {
  timelineEngine(on, ran({ exitCode: 1, stderr: 'Error: open state dir: permission denied' }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })
  expect(await exactText(ui, '取数失败（退出码 1）')).toHaveLength(1)
  expect(await exactText(ui, 'Error: open state dir: permission denied')).toHaveLength(1)
  expect(await exactText(ui, '没有执行器日志')).toHaveLength(0)
  await ui.unmount()
})

test('先开的票的时间线晚到时不覆盖后开的票', async ($, on) => {
  const { clock } = engine(
    on,
    ran({ stdout: sampleStdout }),
    {
      status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }),
      doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
      bash: nth => (nth === 1 ? ran({ exitCode: 1, stderr: 'late failure for OF-1' }) : ran({ stdout: SAMPLE_LOGS })),
    },
    { bash: nth => (nth === 1 ? 1000 : undefined) },
  )
  on('ui.blit', () => ({ value: {} }))
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  const first = ui.press({ key: 'ticket-OF-1' })
  await clock.settle()
  await ui.press({ key: 'detail-back' })
  await ui.press({ key: 'ticket-OF-3' })
  expect(await timelineRows(ui)).toHaveLength(11)

  await clock.advance(1000)
  await first
  expect(await timelineRows(ui)).toHaveLength(11)
  expect(await exactText(ui, 'late failure for OF-1')).toHaveLength(0)
  await ui.unmount()
})

test('票号格式不对时不运行 bash，详情说明原因', async ($, on) => {
  const bad = { repo: '/home/laoxu/github/orca-factory', identifier: 'OF-1; rm -rf x', owner: '执行器', phase: 'gate' }
  const { calls } = logsEngine(on, { ...SAMPLE_STATUS, tickets: [...SAMPLE_STATUS.tickets, bad] })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  await ui.press({ key: 'ticket-OF-1; rm -rf x' })
  expect(await exactText(ui, '票号格式不对')).toHaveLength(1)
  expect(calls.filter(argv => argv[0] === 'bash')).toHaveLength(0)

  await ui.press({ key: 'detail-back' })
  await ui.press({ key: 'ticket-OF-1' })
  expect(await exactText(ui, '票号格式不对')).toHaveLength(0)
  expect(calls.filter(argv => argv[0] === 'bash')).toHaveLength(1)
  await ui.unmount()
})

test('流水线按票号或标题筛选，没有匹配的项目写无匹配', async ($, on) => {
  logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  const field = await ui.find({ key: 'filter-input' })
  expect(field?.props.placeholder).toBe('票号或标题')
  expect(field?.props.submitLabel).toBe('确定')
  expect(field?.props.value).toBe('')
  expect(field?.props.autoFocus).toBe(undefined)
  expect((await ui.find({ key: 'filter' }))?.props.label).toBe('筛选')

  await ui.input({ key: 'filter-input', text: 'zw', kind: 'change' })
  expect(await ticketRows(ui)).toEqual(['pipeline-ZW-7', 'pipeline-ZW-8'])
  expect(await exactText(ui, '无匹配')).toHaveLength(2)

  await ui.input({ key: 'filter-input', text: '冒烟' })
  expect((await ui.find({ key: 'filter-input' }))?.props.value).toBe('冒烟')
  expect(await ticketRows(ui)).toEqual(['pipeline-OF-1'])
  expect((await ui.find({ key: 'filter' }))?.props.label).toBe('筛选：冒烟')
  expect((await ui.find({ key: 'filter-input' }))?.props.placeholder).toBe('空回车清除筛选')

  await ui.input({ key: 'filter-input', text: '' })
  expect((await ticketRows(ui)).length).toBe(5)
  expect(await exactText(ui, '无匹配')).toHaveLength(0)
  expect((await ui.find({ key: 'filter' }))?.props.label).toBe('筛选')
  expect((await ui.find({ key: 'filter-input' }))?.props.placeholder).toBe('票号或标题')
  await ui.unmount()
})

test('打开面板、从详情返回、筛选提交后焦点落在票上，10 秒轮询不移动焦点', async ($, on) => {
  const { clock, focused } = logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  expect(focused).toEqual(['ticket-OF-1'])

  await clock.advance(10_000)
  await clock.settle()
  expect(focused).toEqual(['ticket-OF-1'])

  await ui.press({ key: 'ticket-OF-3' })
  await ui.press({ key: 'detail-back' })
  expect(focused).toEqual(['ticket-OF-1', 'ticket-OF-3'])

  await ui.press({ key: 'filter' })
  expect(focused).toEqual(['ticket-OF-1', 'ticket-OF-3', 'filter-input'])
  await ui.input({ key: 'filter-input', text: 'ZW', kind: 'change' })
  expect(focused).toEqual(['ticket-OF-1', 'ticket-OF-3', 'filter-input'])
  await ui.input({ key: 'filter-input', text: 'ZW' })
  expect(focused).toEqual(['ticket-OF-1', 'ticket-OF-3', 'filter-input', 'ticket-ZW-7'])
  await ui.input({ key: 'filter-input', text: 'nothing-like-this' })
  expect(focused).toEqual(['ticket-OF-1', 'ticket-OF-3', 'filter-input', 'ticket-ZW-7', 'filter'])
  await ui.unmount()
})

test('环境页按变量名筛选，没有匹配的分组写无匹配；切页后清除', async ($, on) => {
  const { focused } = logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-environment' })
  expect((await ui.find({ key: 'filter-input' }))?.props.placeholder).toBe('变量名')
  expect((await ui.find({ key: 'filter' }))?.props.label).toBe('筛选')

  await ui.press({ key: 'filter' })
  expect(focused).toEqual(['ticket-OF-1', 'filter-input'])
  await ui.input({ key: 'filter-input', text: 'proxy', kind: 'change' })
  expect((await ui.find({ key: 'env-HTTPS_PROXY' }))?.text).toBe('HTTPS_PROXYhttp://127.0.0.1:7890')
  expect(await ui.findAll({ key: 'env-gh' })).toHaveLength(0)
  await ui.input({ key: 'filter-input', text: 'proxy' })
  expect(focused).toEqual(['ticket-OF-1', 'filter-input', 'filter'])
  expect((await ui.find({ key: 'env-HTTPS_PROXY' }))?.text).toBe('HTTPS_PROXYhttp://127.0.0.1:7890')
  expect(await ui.findAll({ key: 'env-gh' })).toHaveLength(0)
  expect(await exactText(ui, '工具路径')).toHaveLength(1)
  expect(await exactText(ui, '无匹配')).toHaveLength(2)

  await ui.press({ key: 'page-models' })
  await ui.press({ key: 'page-environment' })
  expect((await ui.find({ key: 'env-gh' }))?.text).toBe('gh/usr/bin/gh')
  expect(await exactText(ui, '无匹配')).toHaveLength(0)
  expect((await ui.find({ key: 'filter-input' }))?.props.value).toBe('')
  await ui.unmount()
})

test('帮助条随视图变化', async ($, on) => {
  logsEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  const help = async () => (await ui.findAll({ type: 'Text' })).filter(one => Object.values(HELP).includes(one.text)).map(one => one.text)

  expect(await help()).toEqual([HELP.list])
  await ui.press({ key: 'ticket-OF-1' })
  expect(await help()).toEqual([HELP.detail])
  await ui.press({ key: 'page-environment' })
  expect(await help()).toEqual([HELP.environment])
  await ui.press({ key: 'page-scheduler' })
  expect(await help()).toEqual([HELP.other])
  await ui.unmount()
})

test('doctor 还没读完时焦点已落在第一张票上', async ($, on) => {
  const { clock, focused } = engine(
    on,
    ran({ stdout: sampleStdout }),
    { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }), doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }) },
    { doctor: 10_000 },
  )
  on('ui.blit', () => ({ value: {} }))
  const opened = $.command.run(runCommand)
  await clock.settle()
  expect(focused).toEqual(['ticket-OF-1'])

  await clock.advance(10_000)
  await opened
  expect(focused).toEqual(['ticket-OF-1'])
})

const startSession = ($: Engine) =>
  $.session.start({ cwd: '/home/laoxu/github/orca-factory', surface: 'terminal', isInteractive: true })

const ticket = (identifier: string, more: Record<string, string> = {}) => ({
  repo: '/home/laoxu/github/orca-factory',
  identifier,
  owner: '执行器',
  phase: 'gate',
  ...more,
})

const statusOf = (reads: unknown[][]) => (nth: number) =>
  ran({ stdout: JSON.stringify({ ...SAMPLE_STATUS, tickets: reads[Math.min(nth, reads.length) - 1] }) })

test('没有面板时会话开始即读 status 写状态栏，之后每 30 秒再读；第一次读取不弹提醒', async ($, on) => {
  const { calls, clock, statuses, toasts } = engine(on, ran({ stdout: sampleStdout }), {
    status: statusOf([SAMPLE_STATUS.tickets, []]),
  })
  await startSession($)
  await clock.settle()
  expect(subcommands(calls)).toEqual(['status'])
  expect(statuses).toEqual(['Driver 在途 4 · 部署屏障 1'])
  expect(toasts).toEqual([])

  await clock.advance(30_000)
  expect(subcommands(calls)).toEqual(['status', 'status'])
  expect(statuses).toEqual(['Driver 在途 4 · 部署屏障 1', 'Driver 空闲'])
  expect(toasts).toEqual(['OF-3 已完成'])
})

test('票进入已合并时弹出含票号的提醒，同一次两张票变化合成一条', async ($, on) => {
  const { clock, toasts } = engine(on, ran({ stdout: sampleStdout }), {
    status: statusOf([
      [ticket('OF-1'), ticket('OF-2')],
      [ticket('OF-1', { phase: '已合并' }), ticket('OF-2')],
      [ticket('OF-2', { stage: 'human' })],
    ]),
  })
  await startSession($)
  await clock.advance(30_000)
  expect(toasts).toEqual(['OF-1 已合并'])

  await clock.advance(30_000)
  expect(toasts).toEqual(['OF-1 已合并', 'OF-2 转人；OF-1 已完成'])
})

test('面板开着停在运行组时后台计时器不重复读取，切到配置组后照常读取', async ($, on) => {
  const { calls, clock } = runtimeEngine(on)
  const statusReads = () => subcommands(calls).filter(one => one === 'status').length
  await startSession($)
  await $.command.run(runCommand)
  expect(statusReads()).toBe(2)

  await clock.advance(30_000)
  expect(statusReads()).toBe(5)

  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-models' })
  await clock.advance(30_000)
  expect(statusReads()).toBe(6)
  await ui.unmount()
})

test('热重载时面板仍开在流水线页，面板轮询照常每 10 秒读取 status', async ($, on) => {
  const { calls, clock } = engine(on, ran({ stdout: sampleStdout }), { status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }) }, {}, true)
  await startSession($)
  await clock.advance(30_000)
  expect(subcommands(calls)).toEqual(['status', 'status', 'status'])
})

test('快照为 unknown 时不比较也不更新比较基准，快照恢复后不重复提醒', async ($, on) => {
  const merged = { ...SAMPLE_STATUS, tickets: [ticket('OF-1', { phase: '已合并' })] }
  const reads = [merged, { state: 'unknown', generatedAt: '0001-01-01T00:00:00Z', tickets: [] }, merged]
  const { clock, statuses, toasts } = engine(on, ran({ stdout: sampleStdout }), {
    status: nth => ran({ stdout: JSON.stringify(reads[Math.min(nth, reads.length) - 1]) }),
  })
  await startSession($)
  await clock.advance(60_000)
  expect(statuses).toEqual(['Driver 在途 1', 'Driver 没有可用的快照', 'Driver 在途 1'])
  expect(toasts).toEqual([])
})

test('停留时长越长精度越低，最长也不超过时长列宽', async ($, on) => {
  const ago = (hours: number, minutes: number) => new Date(NOW - (hours * 60 + minutes) * 60_000).toISOString()
  const tickets = [ticket('OF-1', { since: ago(9, 59) }), ticket('OF-2', { since: ago(10, 15) }), ticket('OF-3', { since: ago(26, 5) }), ticket('OF-4', { since: ago(239, 0) }), ticket('OF-5', { since: ago(250, 0) })]
  runtimeEngine(on, { ...SAMPLE_STATUS, tickets })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  for (const shown of ['9 小时 59 分', '10 小时     ', '1 天 2 小时 ', '9 天 23 小时', '10 天       ']) expect(await exactText(ui, shown)).toHaveLength(1)
  await ui.unmount()
})

test('快照为 unknown 的那几分钟趋势画灰点，不记在途 0', async ($, on) => {
  const unknown = { state: 'unknown', generatedAt: '0001-01-01T00:00:00Z', tickets: [] }
  const { clock } = engine(on, ran({ stdout: sampleStdout }), {
    status: nth => ran({ stdout: JSON.stringify(nth === 1 ? SAMPLE_STATUS : unknown) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
  })
  await $.command.run(runCommand)
  await clock.advance(60_000)
  const ui = await $.ui.mount(PANE)
  expect((await ui.find({ key: 'trend' }))?.text).toBe(`趋势${'·'.repeat(28)}█·近 30 分钟`)
  await ui.unmount()
})

test('c 键复制当前视图：流水线写成不带列宽和框线的纯文本', async ($, on) => {
  const { clipboard, toasts } = runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  expect((await ui.find({ key: 'copy' }))?.props.hotkey).toBe('c')
  await ui.press({ key: 'copy' })

  expect(clipboard.texts).toEqual([
    [
      'Driver 流水线 · active · 006396a · 快照 8 秒前',
      '在途 4   部署屏障 1   待领 0   依赖等待 1',
      '',
      'orca-factory（OF）：main ✓ · core ✓',
      'OF-1 · gate · 4 分钟',
      '  流水线冒烟（OF）',
      'OF-2 · 写 correction · 1 分钟',
      '  修正审查意见',
      'OF-3 · smoke · 2 小时 5 分',
      '  自部署验证',
      '  ↳ 部署 · smoke-intent · abc1234',
      '',
      'ziikoo-web（ZW）：在 feat/login · core ✓',
      'ZW-7 · worker 运行中 · 30 秒',
      '  改登录页',
      'ZW-8 · 依赖等待',
      '  ↳ blocked by ZW-7',
      '',
      'ansible（AN）：main ✓ · 落后 2 · 未提交改动 · core 待同步 #12',
      '空闲',
    ].join('\n'),
  ])
  expect(clipboard.surfaces).toEqual(['terminal'])
  expect(toasts).toEqual(['已复制流水线（20 行）'])
  await ui.unmount()
})

test('详情复制完整时间线，不受面板 15 行的限制', async ($, on) => {
  const many = Array.from({ length: 20 }, (_, i) =>
    JSON.stringify({ time: `2026-10-27T20:${String(10 + i).padStart(2, '0')}:00+08:00`, msg: 'transition', event: 'tick', from: 'gate', to: 'gate' }),
  )
  const { clipboard, toasts } = engine(on, ran({ stdout: sampleStdout }), {
    status: ran({ stdout: JSON.stringify(SAMPLE_STATUS) }),
    doctor: ran({ exitCode: 1, stdout: JSON.stringify(SAMPLE_DOCTOR) }),
    bash: ran({ stdout: many.join('\n') }),
  })
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'ticket-OF-1' })
  await ui.press({ key: 'copy' })

  const lines = (clipboard.texts[0] ?? '').split('\n')
  expect(lines.slice(0, 4)).toEqual(['OF-1 流水线冒烟（OF）', '阶段：gate · 4 分钟', '归属：执行器', '仓库：orca-factory'])
  expect(lines.filter(line => line.endsWith(' 定时检查'))).toHaveLength(20)
  expect(toasts).toEqual([`已复制 OF-1 详情（${lines.length} 行）`])
  await ui.unmount()
})

test('环境页复制时密钥类变量只写是否设置，筛选后只含匹配项', async ($, on) => {
  const { clipboard } = runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  await ui.press({ key: 'page-environment' })
  await ui.press({ key: 'copy' })

  const text = clipboard.texts[0] ?? ''
  expect(text).toContain('工厂目录：/home/laoxu/github/orca-factory')
  expect(text).toContain('AGENT_FEISHU_APP_SECRET：已设置')
  expect(text).toContain('GITHUB_TOKEN：未设置')
  expect(text).toContain('HTTPS_PROXY：http://127.0.0.1:7890')

  await ui.input({ key: 'filter-input', text: 'HTTPS' })
  await ui.press({ key: 'copy' })
  const filtered = clipboard.texts[1] ?? ''
  expect(filtered).toContain('筛选：HTTPS')
  expect(filtered).toContain('HTTPS_PROXY：')
  expect(filtered).not.toContain('GITHUB_TOKEN')
  await ui.unmount()
})

test('复制失败时提示原因，还在读取时不写剪贴板', async ($, on) => {
  const { clipboard, toasts } = runtimeEngine(on)
  const loading = await $.ui.mount(PANE)
  await loading.press({ key: 'copy' })
  expect(clipboard.texts).toEqual([])
  expect(toasts).toEqual(['还在读取，稍后再复制'])
  await loading.unmount()

  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)
  clipboard.refuse = 'no-clipboard'
  await ui.press({ key: 'copy' })
  expect(clipboard.texts).toEqual([])
  expect(toasts.at(-1)).toBe('复制失败：没有可用的剪贴板')
  await ui.unmount()
})

test('复制跟随选中的仓库和筛选词，模型页不带原始配置', async ($, on) => {
  const { clipboard } = runtimeEngine(on)
  await $.command.run(runCommand)
  const ui = await $.ui.mount(PANE)

  await ui.input({ key: 'filter-input', text: '冒烟' })
  await ui.press({ key: 'copy' })
  const filtered = clipboard.texts[0] ?? ''
  expect(filtered).toContain('筛选：冒烟')
  expect(filtered).toContain('OF-1 · gate')
  expect(filtered).not.toContain('OF-2')

  await ui.press({ key: 'page-models' })
  await ui.press({ key: 'copy' })
  const models = clipboard.texts[1] ?? ''
  expect(models.split('\n').slice(0, 2)).toEqual(['Driver 模型 · orca-factory', '角色 · Agent · 模型 · 强度 · 来源键'])
  expect(models).not.toContain('env -u')

  await ui.select({ key: 'repo', value: 'ziikoo-web' })
  await ui.press({ key: 'copy' })
  expect(clipboard.texts[2]).toContain('Driver 模型 · ziikoo-web')
  await ui.unmount()
})

test('SCOPE调度等待计数与复制文本保留具体占用路径', async ($, on) => {
 const status=JSON.parse(GENERATED_SCOPE_STATUS)
 for (const ticket of status.tickets) ticket.repo=SAMPLE_CONFIG.repos[0]!.path
 const {clipboard}=runtimeEngine(on,status)
 await $.command.run(runCommand)
 const ui=await $.ui.mount(PANE)
 expect((await ui.find({type:'Text',text:/^在途/}))?.text).toBe('在途 1   部署屏障 0   待领 0   调度等待 2')
 await ui.press({key:'copy'})
 expect(clipboard.texts[0]).toContain('WAW-532 · 调度等待')
 expect(clipboard.texts[0]).toContain('WAW-530 candidate=src/callback/* occupied=src/callback/payload.ts rule=candidate-pattern source=actual')
 expect(clipboard.texts[0]).not.toContain('依赖等待')
 await ui.unmount()
})
