'use strict'
const $ = id => document.getElementById(id)
const hint = $('filename').textContent
let key = '', selected = []
let balanceQuery, modelQuery
const balances = new Map()

function node(tag, text, style = '') {
  const el = document.createElement(tag)
  el.textContent = text
  el.className = style
  return el
}

function cacheLabel(cached, total, source) {
  if (cached == null || !(total > 0)) return '缓存率未知'
  const method = {credits: '积分校准估算', prefix: '前缀估算', mixed: '含估算', upstream: '上游实报'}[source]
  return `缓存命中 ${(100 * cached / total).toFixed(1)}%（${cached} / ${total}）${method ? ' · ' + method : ''}`
}

function clearInput() {
  selected = []
  $('file').value = $('json').value = ''
  $('filename').textContent = hint
}

function lock() {
  key = $('key').value = ''
  balanceQuery?.abort()
  balances.clear()
  closeModels()
  $('policy-dialog').close()
  $('policy-name').textContent = $('policy-error').textContent = ''
  $('policy-form').reset()
  $('policy-form').onsubmit = null
  $('routing-mode').onchange = $('open-chat').onclick = null
  $('pool-count').textContent = $('routing-hint').textContent = ''
  playground.reset()
  keyPanel.reset()
  $('open-keys').hidden = $('open-chat').hidden = true
  $('accounts').replaceChildren()
  $('results').replaceChildren()
  $('notice').textContent = ''
  $('workspace').hidden = $('lock').hidden = true
  $('login').hidden = false
  clearInput()
}

async function run(action) {
  $('notice').textContent = ''
  const fields = document.querySelectorAll('main :is(button,input,textarea,select):enabled')
  fields.forEach(el => { el.disabled = true })
  try {
    await action()
  } catch (err) {
    $('notice').textContent = err.message
  } finally {
    fields.forEach(el => { el.disabled = false })
  }
}

async function adminRequest(path, method = 'GET', body, signal) {
  const res = await fetch('/admin' + path, {
    method, body, signal, redirect: 'error', cache: 'no-store',
    headers: {Authorization: 'Bearer ' + key, 'Content-Type': 'application/json'}
  })
  if (res.status === 401 && !signal?.aborted) {
    lock()
    $('notice').textContent = '管理密钥不正确，请使用 ADMIN_API_KEY。'
    throw Error($('notice').textContent)
  }
  if (!res.ok) {
    const data = await res.json().catch(() => null)
    const err = Error(data?.error?.message || `请求失败（HTTP ${res.status}）`)
    err.code = data?.error?.code
    throw err
  }
  return res
}

async function api(path = '/accounts', method, body, signal) {
  return (await adminRequest(path, method, body, signal)).json()
}

function showReporting({enabled, overridden, defaultEnabled}) {
  const status = enabled ? '实报优先，缺失时补充估算' : '仅上报实测值'
  $('reporting-state').textContent = `${status} · ${overridden ? '管理页设置' : '环境默认值'}`
  $('reporting-toggle').textContent = enabled ? '关闭估算上报' : '开启估算上报'
  $('reporting-reset').hidden = !overridden
  const change = (next, reset) => {
    const action = next ? '开启' : '关闭'
    if (next !== enabled && !confirm(`${action}所有 API Key 的估算上报？这可能改变 TokenFlows 对新请求的计费。`)) return
    run(async () => {
      const updated = await api('/config/usage-reporting', reset ? 'DELETE' : 'PUT', reset ? undefined : JSON.stringify({enabled: next}))
      showReporting(updated)
    })
  }
  $('reporting-toggle').onclick = () => change(!enabled, false)
  $('reporting-reset').onclick = () => change(defaultEnabled, true)
}

function showLimit({maxConcurrency, defaultConcurrency, overridden, maximum}) {
  $('limit').max = maximum
  $('limit').value = maxConcurrency
  $('range').textContent = `（1–${maximum}）`
  $('effective').textContent = `当前上限 ${maxConcurrency} · ${overridden ? '管理页设置' : '环境默认值'}`
  $('reset-limit').textContent = `恢复默认（${defaultConcurrency}）`
  $('reset-limit').hidden = !overridden
  $('limit-result').textContent = ''
}

function changeLimit(reset) {
  const input = $('limit')
  if (!reset && !input.reportValidity()) return
  const body = reset ? undefined : JSON.stringify({maxConcurrency: input.valueAsNumber})
  $('limit-result').textContent = ''
  run(async () => {
    const settings = await api('/concurrency', reset ? 'DELETE' : 'PUT', body)
    showLimit(settings)
    $('limit-result').textContent = reset
      ? `已恢复默认上限 ${settings.maxConcurrency}。`
      : `已保存，新请求立即按 ${settings.maxConcurrency} 并发处理。重启后仍然有效。`
  })
}

$('limit').oninput = () => { $('limit-result').textContent = '' }
$('limit-form').onsubmit = event => {
  event.preventDefault()
  changeLimit(false)
}
$('reset-limit').onclick = () => changeLimit(true)

const credits = new Intl.NumberFormat('zh-CN', {maximumFractionDigits: 2})
const localTime = new Intl.DateTimeFormat('zh-CN', {
  year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23'
})

function dateLine(label, value) {
  const line = node('div', label + ' ')
  const date = new Date(typeof value === 'number' ? value * 1000 : value)
  if (value && Number.isFinite(date.getTime())) {
    const time = node('time', localTime.format(date))
    time.dateTime = date.toISOString()
    line.append(time)
  } else {
    line.append('—')
  }
  return line
}

function showBalance(el, expiresAt, balance, error) {
  const quota = node('div', error || '正在查询积分…', error ? 'error' : '')
  const dates = node('div', '', 'dates')
  if (balance) {
    const {remaining, usageLimit, currentUsage, nextResetAt, expirations = []} = balance
    const pct = usageLimit > 0 ? 100 * remaining / usageLimit : 0
    quota.classList.toggle('low', pct <= 10)
    const amount = node('div', '剩余积分 ', 'actions')
    const value = node('span', '')
    value.append(node('b', credits.format(remaining)), ' / ' + credits.format(usageLimit))
    amount.append(value)
    const track = node('div', '', 'track')
    const bar = node('span', '')
    bar.style.width = Math.min(100, pct) + '%'
    track.append(bar)
    const caption = node('div', balance.subscriptionTitle || '', 'actions')
    caption.append(node('span', '已用 ' + credits.format(currentUsage)))
    quota.replaceChildren(amount, track, caption)
    dates.append(dateLine('积分重置', nextResetAt))
    for (const item of expirations) {
      const kind = item.kind === 'trial' ? '试用' : '奖励'
      dates.append(dateLine(`${kind} ${credits.format(item.remaining)} 积分到期`, item.expiresAt))
    }
  }
  dates.append(dateLine('令牌到期', balance?.tokenExpiresAt || expiresAt))
  el.replaceChildren(quota, dates)
}

// Keep one of the three admin slots available for switching or looking up
// models. A failed balance never blocks the rest of the list.
async function loadBalances(queue, signal) {
  while (queue.length && !signal.aborted) {
    const {id, el, expiresAt, onStatus} = queue.shift()
    try {
      const balance = await api(`/accounts/${id}/balance`, 'GET', undefined, signal)
      if (signal.aborted) return
      balances.set(id, balance)
      showBalance(el, expiresAt, balance)
      if (balance.routing) onStatus(balance.routing)
    } catch (err) {
      if (!signal.aborted) showBalance(el, expiresAt, null, '积分查询失败：' + err.message)
    }
  }
}

function modelRow(id, {modelId, modelName, rateMultiplier, supportedInputTypes = [], tokenLimits = {}}) {
  const row = node('div', '', 'model')
  const info = node('div', '')
  info.append(node('strong', modelName || modelId))
  if (modelName && modelName !== modelId) info.append(node('code', modelId, 'small'))
  const modes = supportedInputTypes.map(type => type === 'TEXT' ? '文本' : type === 'IMAGE' ? '图片' : type)
  info.append(node('small', '输入：' + (modes.join('、') || '—')))
  const tokens = node('div', '', 'tokens')
  const limit = n => n > 0 ? n.toLocaleString('zh-CN') : '—'
  tokens.append(`输入 ${limit(tokenLimits.maxInputTokens)} · 输出 ${limit(tokenLimits.maxOutputTokens)}`, node('small', ' Tokens'))
  const actions = node('div', '', 'actions')
  const test = node('button', '测试')
  test.setAttribute('aria-label', `测试 ${modelId}`)
  test.onclick = () => {
    closeModels()
    playground.open(id, modelId)
  }
  actions.append(node('span', rateMultiplier == null ? '—' : rateMultiplier + '×', 'rate'), test)
  row.append(info, tokens, actions)
  return row
}

function closeModels() {
  modelQuery?.abort()
  $('models').close()
  $('model-account').textContent = $('catalog').textContent = ''
}
$('close-models').onclick = closeModels
$('models').oncancel = closeModels

async function showModels(id, label) {
  modelQuery = new AbortController()
  const {signal} = modelQuery
  const catalog = $('catalog')
  $('models-title').textContent = '支持模型与积分倍率'
  $('model-account').textContent = label
  catalog.textContent = '正在查询支持模型…'
  $('models').showModal()
  try {
    const {models} = await api(`/accounts/${id}/models`, 'GET', undefined, signal)
    if (signal.aborted) return
    $('models-title').textContent += `（${models.length}）`
    if (!models.length) catalog.textContent = '该账号暂未列出可用模型。'
    else catalog.replaceChildren(...models.map(model => modelRow(id, model)))
  } catch (err) {
    if (!signal.aborted) catalog.replaceChildren(node('div', '模型查询失败：' + err.message, 'error'))
  }
}

const routeReasons = {manual: '已禁用', revoked: '令牌失效', failures: '连续认证失败', quota: '积分已用尽', reserve: '达到保留底线'}
const routeHealth = {healthy: '正常', warning: '警告', degraded: '降级', unhealthy: '暂时避让'}

function routeInfo(item) {
  const info = node('div', '', 'route-info')
  const state = routeReasons[item.disabledReason] || routeHealth[item.health] || '正常'
  info.append(node('b', 'P' + item.priority), node('span', state, item.disabledReason || item.health !== 'healthy' ? 'error' : 'active'),
    node('span', `RPM ${item.rpm} / ${item.maxRpm || '不限'}`), node('span', `并发 ${item.inFlight} / 20`),
    node('span', `成功 ${item.successCount} · 连续失败 ${item.failureCount} · 限流 ${item.throttleCount}`))
  const reserve = []
  if (item.reservePercent) reserve.push(item.reservePercent + '%')
  if (item.reserveCredits) reserve.push(item.reserveCredits + ' 积分')
  if (reserve.length) info.append(node('span', '保留 ' + reserve.join(' / ')))
  if (item.lastUsedAt) info.append(dateLine('最近调用', item.lastUsedAt))
  if (item.quotaReset) info.append(dateLine('预计恢复', item.quotaReset))
  return info
}

async function updatePolicy(id, change) {
  return api(`/accounts/${id}/policy`, 'PUT', JSON.stringify(change))
}

function editPolicy(item, label) {
  $('policy-name').textContent = label
  $('policy-error').textContent = ''
  $('policy-priority').value = item.priority
  $('policy-rpm').value = item.maxRpm
  $('policy-percent').value = item.reservePercent
  $('policy-credits').value = item.reserveCredits
  $('policy-form').onsubmit = event => {
    event.preventDefault()
    const change = {priority: $('policy-priority').valueAsNumber, maxRpm: $('policy-rpm').valueAsNumber,
      reservePercent: $('policy-percent').valueAsNumber, reserveCredits: $('policy-credits').valueAsNumber}
    run(async () => {
      try {
        const data = await updatePolicy(item.id, change)
        $('policy-dialog').close()
        render(data)
      } catch (err) {
        $('policy-error').textContent = err.message
      }
    })
  }
  $('policy-dialog').showModal()
}
$('cancel-policy').onclick = () => $('policy-dialog').close()

function render({active, accounts, mode}, refresh = false) {
  balanceQuery?.abort()
  const picker = $('routing-mode')
  picker.value = mode
  picker.onchange = () => run(async () => {
    try {
      render(await api('/config/load-balancing', 'PUT', JSON.stringify({mode: picker.value})))
    } catch (err) {
      picker.value = mode
      throw err
    }
  })
  function showCount() {
    $('pool-count').textContent = `可用 ${accounts.filter(a => !a.disabledReason).length} / ${accounts.length} 个导入账号`
  }
  showCount()
  $('routing-hint').textContent = !active ? '当前使用 CLI 默认登录。选择一个导入账号即可启用账号池。' : mode === 'balanced'
    ? '新会话在可用账号之间轮询，不区分优先级。'
    : '优先使用首选账号，不可用时按优先级从小到大选择，同级轮询。'
  balanceQuery = new AbortController()
  const queue = []
  const list = $('accounts')
  list.replaceChildren()
  $('dates-note').hidden = !accounts.length
  const cli = {id: '', name: 'CLI 默认登录', provider: '由 kiro-cli 管理，无法查询账号额度与倍率'}
  const choices = [...accounts, cli]
  playground.setAccounts(choices, active)
  keyPanel.setAccounts(choices, active)
  $('open-keys').hidden = $('open-chat').hidden = false
  $('open-chat').onclick = () => {
    const preferred = choices.find(c => c.id === active && !c.disabledReason) || choices.find(c => !c.disabledReason)
    playground.open(preferred.id)
  }
  for (const item of choices) {
    const {id, name, provider, expiresAt, disabledReason} = item
    const label = name || '账号 ' + id.slice(0, 6)
    const row = node('div', '', 'row')
    const info = node('div', '', 'fill')
    info.append(node('strong', label), node('div', provider || 'Social', 'small'))
    row.append(info)
    if (active === id && (!id || mode === 'priority')) row.append(node('span', id ? '首选' : '使用中', 'active'))
    const chat = node('button', '对话')
    chat.disabled = !!disabledReason
    chat.onclick = () => playground.open(id)
    row.append(chat)
    if (id) {
      const models = node('button', '支持模型')
      models.onclick = () => showModels(id, label)
      const policy = node('button', '调度设置')
      policy.onclick = () => editPolicy(item, label)
      const toggle = node('button', item.disabled ? '启用' : '禁用')
      toggle.onclick = () => run(async () => render(await updatePolicy(id, {disabled: !item.disabled})))
      row.append(models, policy, toggle)
      if (!item.disabled && (item.failureCount || ['failures', 'revoked'].includes(disabledReason))) {
        const reset = node('button', '重置异常')
        reset.onclick = () => run(async () => render(await updatePolicy(id, {reset: true})))
        row.append(reset)
      }
    }
    if (active !== id && !disabledReason && (!id || !active || mode === 'priority')) {
      const use = node('button', !id ? '切换到 CLI' : mode === 'balanced' ? '启用账号池' : '设为首选')
      use.onclick = () => run(async () => render(await api(`/accounts/${id || 'cli'}/activate`, 'POST')))
      row.append(use)
    }
    if (id) {
      const remove = node('button', '删除', 'remove')
      remove.onclick = () => {
        if (confirm(`删除「${label}」的本地凭据？删除后需要重新导入。`)) {
          run(async () => {
            const data = await api('/accounts/' + id, 'DELETE')
            balances.delete(id)
            render(data)
          })
        }
      }
      const el = node('div', '', 'balance')
      row.append(remove, routeInfo(item), el)
      if (refresh) balances.delete(id)
      if (item.disabled || disabledReason === 'revoked') {
        el.append(node('span', '暂停自动查询积分'), dateLine('令牌到期', expiresAt))
      } else {
        showBalance(el, expiresAt, balances.get(id))
        if (!balances.has(id)) queue.push({id, el, expiresAt, onStatus(status) {
          const changed = item.disabledReason !== status.disabledReason
          Object.assign(item, {disabledReason: null, quotaReset: null}, status)
          row.querySelector('.route-info').replaceWith(routeInfo(item))
          if (changed) {
            chat.disabled = !!item.disabledReason
            showCount()
            playground.setAccounts(choices, active)
            keyPanel.setAccounts(choices, active)
          }
        }})
      }
    }
    list.append(row)
  }
  for (let i = 0; i < 2; i++) loadBalances(queue, balanceQuery.signal)
}

function selectFiles(files) {
  if (!files.length || $('import').disabled) return
  // FileList may be live; copy it before clearing the input element.
  const chosen = Array.from(files)
  clearInput()
  selected = chosen
  $('filename').textContent = selected.map(f => f.name).join('、')
  $('results').replaceChildren()
}

// KAM exports may contain unrelated private data. Strip everything except the
// fields needed by the importer, even when the user pastes a whole backup.
const fields = ['email', 'nickname', 'idp', 'provider', 'authMethod', 'refreshToken', 'clientId', 'clientSecret',
  'clientIdHash', 'region', 'authRegion', 'apiRegion', 'profileArn', 'tokenEndpoint', 'issuerUrl', 'scopes', 'disabled',
  'priority', 'maxRpm', 'reservePercent', 'reserveCredits']
function pickFields(row, names) {
  const out = {}
  for (const name of names) {
    const value = row?.[name]
    if (value == null) continue
    if (name === 'scopes' && Array.isArray(value) && value.every(v => typeof v === 'string')) {
      out.scopes = value.join(' ')
    } else if (typeof value === 'object') {
      // Mark only this row invalid instead of sending unexpected nested data.
      return {}
    } else {
      out[name] = value
    }
  }
  return out
}
function importRow(row) {
  if (row?.credentials === undefined) return pickFields(row, fields)
  const out = pickFields(row, ['email', 'nickname', 'idp', 'provider', 'profileArn', 'disabled', 'priority', 'maxRpm', 'reservePercent', 'reserveCredits'])
  out.credentials = pickFields(row.credentials, fields)
  return out
}

async function payload(files) {
  const text = $('json').value.trim()
  if (!files.length && !text) return ''
  const sources = files.length ? files : [new Blob([text])]
  if (sources.reduce((sum, f) => sum + f.size, 0) > 2 * 1024 * 1024) throw Error('文件总大小不能超过 2 MiB。')
  if (files.length > 100) throw Error('一次最多选择 100 个文件。')
  const values = await Promise.all(sources.map(async file => {
    const text = await file.text()
    try { return JSON.parse(text) } catch { throw Error(`${file.name || '输入内容'} 不是有效的 JSON。`) }
  }))
  // Native IdC login and device registration files must match by hash, not order.
  const token = values.find(v => v?.clientIdHash && !v.clientSecret && !/^(social|google|github)$/i.test(v.authMethod || v.provider))
  if (token) {
    const hash = String(token.clientIdHash).toLowerCase()
    const client = values[files.findIndex(f => f.name.toLowerCase() === hash + '.json')]
    if (!/^(?:[a-f\d]{40}|[a-f\d]{64})$/.test(hash) || files.length !== 2 || !client?.clientId || !client.clientSecret || client.refreshToken) {
      throw Error('请同时选择登录文件和以 clientIdHash 命名的客户端 JSON 文件，且不要混入其他账号。')
    }
    return JSON.stringify(importRow({...token, authMethod: 'idc', clientId: client.clientId, clientSecret: client.clientSecret}))
  }
  const rows = values.flatMap(v => Array.isArray(v?.accounts) ? v.accounts : v)
  if (!rows.length || rows.length > 100) throw Error('每次请导入 1 至 100 个账号。')
  return JSON.stringify(rows.map(importRow))
}

$('login').querySelector('form').onsubmit = event => {
  event.preventDefault()
  if (!window.isSecureContext) {
    $('notice').textContent = '请使用 HTTPS 或本机地址 http://127.0.0.1 访问。'
    return
  }
  key = $('key').value.trim()
  $('key').value = ''
  run(async () => {
    const [accounts, settings, reporting] = await Promise.all([api(), api('/concurrency'), api('/config/usage-reporting')])
    render(accounts)
    showLimit(settings)
    showReporting(reporting)
    $('login').hidden = true
    $('workspace').hidden = $('lock').hidden = false
  })
}
$('lock').onclick = lock
$('reload').onclick = () => run(async () => render(await api(), true))
$('pick').onclick = () => $('file').click()
$('file').onchange = e => selectFiles(e.target.files)
$('drop').ondragover = e => { e.preventDefault(); $('drop').classList.add('over') }
$('drop').ondragleave = () => $('drop').classList.remove('over')
$('drop').ondrop = e => {
  e.preventDefault()
  $('drop').classList.remove('over')
  selectFiles(e.dataTransfer.files)
}
$('json').oninput = () => {
  selected = []
  $('file').value = ''
  $('filename').textContent = hint
}
$('clear').onclick = () => { clearInput(); $('results').replaceChildren() }
$('import').onclick = () => run(async () => {
  const results = $('results')
  results.replaceChildren()
  const body = await payload(selected)
  if (!body) throw Error('请先选择文件或粘贴 JSON。')
  results.textContent = '正在验证账号，请勿关闭页面…'
  let rows
  try {
    rows = (await api('/accounts/import', 'POST', body)).results
  } finally {
    results.replaceChildren()
  }
  const count = status => rows.filter(row => row.status === status).length
  results.append(node('strong', `成功 ${count('imported')} · 重复 ${count('duplicate')} · 失败 ${count('failed')}`))
  for (const row of rows) {
    if (row.status === 'failed') results.append(node('div', `第 ${row.index} 项：${row.message}`, 'error'))
  }
  if (!count('failed')) clearInput()
  render(await api())
})
window.addEventListener('pagehide', lock)
