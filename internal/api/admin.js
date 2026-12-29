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
  $('accounts').replaceChildren()
  $('results').replaceChildren()
  $('notice').textContent = ''
  $('workspace').hidden = $('lock').hidden = true
  $('login').hidden = false
  clearInput()
}

async function run(action) {
  $('notice').textContent = ''
  const fields = document.querySelectorAll('button, input, textarea')
  fields.forEach(el => { el.disabled = true })
  try {
    await action()
  } catch (err) {
    $('notice').textContent = err.message
  } finally {
    fields.forEach(el => { el.disabled = false })
  }
}

async function api(path = '/accounts', method = 'GET', body, signal) {
  const res = await fetch('/admin' + path, {
    method, body, signal, redirect: 'error', cache: 'no-store',
    headers: {Authorization: 'Bearer ' + key, 'Content-Type': 'application/json'}
  })
  if (res.status === 401 && !signal?.aborted) {
    lock()
    $('notice').textContent = '管理密钥不正确，请使用 ADMIN_API_KEY。'
    throw Error($('notice').textContent)
  }
  const data = await res.json()
  if (!res.ok) throw Error(data.error?.message || '请求失败，请刷新列表确认账号状态。')
  return data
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
    const {id, el, expiresAt} = queue.shift()
    try {
      const balance = await api(`/accounts/${id}/balance`, 'GET', undefined, signal)
      if (signal.aborted) return
      balances.set(id, balance)
      showBalance(el, expiresAt, balance)
    } catch (err) {
      if (!signal.aborted) showBalance(el, expiresAt, null, '积分查询失败：' + err.message)
    }
  }
}

function modelRow({modelId, modelName, rateMultiplier, supportedInputTypes = [], tokenLimits = {}}) {
  const row = node('div', '', 'model')
  const info = node('div', '')
  info.append(node('strong', modelName || modelId))
  if (modelName && modelName !== modelId) info.append(node('code', modelId, 'small'))
  const modes = supportedInputTypes.map(type => type === 'TEXT' ? '文本' : type === 'IMAGE' ? '图片' : type)
  info.append(node('small', '输入：' + (modes.join('、') || '—')))
  const tokens = node('div', '', 'tokens')
  const limit = n => n > 0 ? n.toLocaleString('zh-CN') : '—'
  tokens.append(`输入 ${limit(tokenLimits.maxInputTokens)} · 输出 ${limit(tokenLimits.maxOutputTokens)}`, node('small', ' Tokens'))
  row.append(info, tokens, node('span', rateMultiplier == null ? '—' : rateMultiplier + '×', 'rate'))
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
    else catalog.replaceChildren(...models.map(modelRow))
  } catch (err) {
    if (!signal.aborted) catalog.replaceChildren(node('div', '模型查询失败：' + err.message, 'error'))
  }
}

function render({active, accounts}, refresh = false) {
  balanceQuery?.abort()
  balanceQuery = new AbortController()
  const queue = []
  const list = $('accounts')
  list.replaceChildren()
  $('dates-note').hidden = !accounts.length
  const cli = {id: '', name: 'CLI 默认登录', provider: '由 kiro-cli 管理，无法查询账号额度与倍率'}
  for (const {id, name, provider, expiresAt} of [...accounts, cli]) {
    const label = name || '账号 ' + id.slice(0, 6)
    const row = node('div', '', 'row')
    const info = node('div', '', 'fill')
    info.append(node('strong', label), node('div', provider || 'Social', 'small'))
    row.append(info)
    if (active === id) row.append(node('span', '使用中', 'active'))
    if (id) {
      const models = node('button', '支持模型')
      models.onclick = () => showModels(id, label)
      row.append(models)
    }
    if (active !== id) {
      const use = node('button', '切换')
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
      row.append(remove, el)
      if (refresh) balances.delete(id)
      showBalance(el, expiresAt, balances.get(id))
      if (!balances.has(id)) queue.push({id, el, expiresAt})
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
  'clientIdHash', 'region', 'authRegion', 'apiRegion', 'profileArn', 'tokenEndpoint', 'issuerUrl', 'scopes', 'disabled']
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
  const out = pickFields(row, ['email', 'nickname', 'idp', 'provider', 'profileArn', 'disabled'])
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
    const [accounts, settings] = await Promise.all([api(), api('/concurrency')])
    render(accounts)
    showLimit(settings)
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
