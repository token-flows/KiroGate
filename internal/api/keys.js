'use strict'

const keyPanel = (() => {
  const panel = $('key-panel'), editor = $('key-editor'), reveal = $('key-reveal')
  const names = {active: '可用', disabled: '已禁用', expired: '已过期', exhausted: '额度用尽', unbound: '账号失效'}
  const format = new Intl.NumberFormat('zh-CN', {maximumFractionDigits: 9})
  const amount = nanos => format.format(nanos / 1e9)
  const date = value => value ? localTime.format(new Date(value)) : '—'
  const scope = item => item.boundCredentialIds || []
  let rows = [], accounts = new Map(), active, editing, busy = false, controller
  let disabled = new Set()

  function setAccounts(choices, current) {
    accounts = new Map(choices.map(({id, name}) => [id || 'cli', name || '账号 ' + id.slice(0, 6)]))
    active = current || 'cli'
    disabled = new Set(choices.filter(c => c.disabled || c.disabledReason).map(c => c.id))
    if (panel.open) renderKeys()
  }

  function reset() {
    controller?.abort()
    for (const dlg of [$('key-confirm'), reveal, editor, $('key-usage'), panel]) dlg.close()
    $('key-confirm-text').textContent = ''
    $('key-yes').onclick = null
    rows = []
    accounts.clear()
    disabled.clear()
    editing = active = null
    $('new-secret').value = $('keys-search').value = $('keys-filter').value = ''
    $('key-form').reset()
    for (const id of ['key-list', 'key-bindings', 'usage-data', 'usage-title', 'keys-error', 'key-edit-error', 'keys-count']) $(id).replaceChildren()
  }

  function target(item) {
    const ids = scope(item)
    if (!ids.length) return !disabled.has(active) ? active : [...accounts.keys()].find(id => id !== 'cli' && !disabled.has(id))
    return ids.find(id => accounts.has(id) && !disabled.has(id))
  }

  function state(item) {
    if (!item.enabled) return 'disabled'
    if (item.expiresAt && Date.parse(item.expiresAt) <= Date.now()) return 'expired'
    if (!target(item)) return 'unbound'
    if (item.spendingLimit != null && spent(item) >= Math.round(item.spendingLimit * 1e9)) return 'exhausted'
    return 'active'
  }

  function spent(item) {
    return item.limitUnit === 'credits' ? item.usage.creditsNanos : item.usage.costNanos
  }

  function field(label, text) {
    const el = node('div', '')
    el.append(node('small', label), text)
    return el
  }

  function button(label, action, style) {
    const b = node('button', label, style)
    b.onclick = action
    return b
  }

  function confirmChange(label, message, action) {
    $('key-confirm-text').textContent = message
    $('key-yes').textContent = label
    $('key-yes').onclick = () => {
      $('key-confirm').close()
      action()
    }
    $('key-confirm').showModal()
  }
  $('key-no').onclick = () => $('key-confirm').close()

  function renderKeys() {
    const list = $('key-list')
    const query = $('keys-search').value.trim().toLowerCase()
    const filter = $('keys-filter').value
    list.replaceChildren()
    for (const item of rows) {
      const {name, masked, usage, id, spendingLimit, limitUnit} = item
      const status = state(item)
      const binding = scope(item).map(i => accounts.get(i) || '已删除的账号').join('、') || '跟随全局策略'
      if (filter && filter !== status) continue
      if (query && ![name, masked, binding].join(' ').toLowerCase().includes(query)) continue
      const row = node('div', '', 'key-entry')
      const head = node('div', '', 'actions')
      head.append(node('strong', name, 'fill'), node('code', masked || '环境变量', 'small'),
        node('span', names[status], 'state ' + (status === 'active' ? 'active' : 'error')))
      const info = node('div', '', 'key-info')
      const identity = field('绑定账号', binding)
      identity.append(node('small', item.expiresAt ? '到期 ' + date(item.expiresAt) : '永不过期'))
      if (item.createdAt) identity.append(node('small', '创建 ' + date(item.createdAt)))
      const unit = limitUnit === 'credits' ? '积分' : '美元（估算）'
      const budget = field('累计用量 / 上限', `${amount(spent(item))} / ${spendingLimit == null ? '不限' : format.format(spendingLimit)} ${unit}`)
      if (spendingLimit != null) {
        const track = node('div', '', 'track')
        const bar = node('span', '')
        const fraction = spent(item) / Math.round(spendingLimit * 1e9)
        bar.style.width = Math.min(100, fraction * 100) + '%'
        budget.classList.toggle('low', fraction >= 0.9)
        track.append(bar)
        budget.append(track, node('small', `剩余 ${amount(Math.max(0, Math.round(spendingLimit * 1e9) - spent(item)))} ${unit}`))
      }
      const stats = field('已结算对话', `${usage.requests} 次`)
      stats.append(node('small', `输入 ${usage.inputTokens} · 输出 ${usage.outputTokens} Tokens${usage.estimatedTokens ? '（含估算）' : ''}`), node('small', '最近使用 ' + date(item.lastUsedAt)))
      if (usage.estimatedCredits) budget.append(node('small', `${usage.estimatedCredits} 次使用估算积分`))
      info.append(identity, budget, stats)
      const actions = node('div', '', 'actions key-actions')
      const test = button('对话测试', () => playground.open(target(item), null, item))
      test.disabled = status !== 'active'
      actions.append(test, button('用量明细', () => showUsage(item)))
      if (id !== 'primary') {
        actions.append(button('编辑', () => edit(item)), button(item.enabled ? '禁用' : '启用', () => {
          const toggle = () => update(`/${id}`, 'PUT', {enabled: !item.enabled})
          if (item.enabled) confirmChange('确认禁用', `禁用「${name}」后，新请求将被拒绝。`, toggle)
          else toggle()
        }), button('重新生成', () => {
          confirmChange('重新生成', `重新生成「${name}」后，旧密钥立即失效，保留现有用量和限制。`, () => update(`/${id}/rotate`, 'POST'))
        }))
      }
      if (usage.requests) actions.append(button('重置用量', () => {
        confirmChange('重置用量', `清空「${name}」的统计与明细？已用额度将恢复，此操作不可撤销。`, () => update(`/${id}/usage`, 'DELETE'))
      }))
      if (id !== 'primary') actions.append(button('删除', () => {
        confirmChange('永久删除', `永久删除「${name}」及用量记录？此操作不可撤销。`, () => update(`/${id}`, 'DELETE'))
      }, 'remove'))
      row.append(head, info, actions)
      list.append(row)
    }
    $('keys-count').textContent = `显示 ${list.childElementCount} / ${rows.length} 个`
    if (!list.childElementCount) list.append(node('p', '没有符合条件的密钥。'))
  }

  function showUsage(item) {
    perform(async signal => {
      const data = await api(`/api-keys/${item.id}/usage`, 'GET', undefined, signal)
      if (signal.aborted) return
      $('usage-title').textContent = item.name + ' · 用量明细'
      const content = $('usage-data')
      content.replaceChildren()
      const line = (name, usage, detail) => {
        const el = node('div', '', 'usage-line')
        const label = field(detail || `${usage.requests} 次对话`, name)
        if (usage.accountId) label.append(node('small', accounts.get(usage.accountId) || '已删除的账号'))
        const tokens = field('输入 / 输出 Tokens', `${usage.inputTokens} / ${usage.outputTokens}`)
        if (usage.estimatedTokens) tokens.append(node('small', `其中 ${usage.estimatedTokens} 次为本地估算`))
        if (usage.sessionRef) {
          const mode = usage.warmSessions ? '进程复用' : usage.reusedSessions ? '会话恢复' : '新建'
          label.append(node('small', `ACP ${usage.sessionRef} · 第 ${usage.sessionTurn} 轮 · ${mode}`, 'session-ref'))
          tokens.append(node('small', `本轮发送约 ${usage.deltaInputTokens} Tokens`))
        } else if (usage.reusedSessions) {
          label.append(node('small', detail ? 'ACP 会话已复用' : `会话复用 ${usage.reusedSessions} 次，其中进程复用 ${usage.warmSessions} 次`))
        }
        if (usage.requests) {
          const source = usage.cacheSource || (usage.estimatedCache ? 'mixed' : '')
          tokens.append(node('small', cacheLabel(usage.cachedTokens, usage.cacheInputTokens, source)))
        }
        const cost = field('积分 / 估算美元', `${amount(usage.creditsNanos)} / $${amount(usage.costNanos)}`)
        cost.append(node('small', `实扣 ${usage.requests - usage.estimatedCredits} 次 · 估算 ${usage.estimatedCredits} 次`))
        el.append(label, tokens, cost)
        content.append(el)
      }
      line('累计', data.usage)
      if (data.usage.requests) {
        content.append(node('h3', '按模型汇总'))
        for (const [name, usage] of Object.entries(data.byModel)) line(name, usage)
        content.append(node('h3', '最近结算 · 最多 50 条'))
        for (const row of data.recent) line(row.model, row, `${date(row.at)} · ${row.stream ? '流式' : '非流式'}`)
      } else content.append(node('p', '还没有已结算的对话。'))
      $('key-usage').showModal()
    })
  }

  function edit(item) {
    editing = item
    $('key-edit-error').textContent = ''
    $('key-title').textContent = item ? '编辑密钥' : '创建密钥'
    $('key-save').textContent = item ? '保存设置' : '创建密钥'
    $('key-name').value = item?.name || ''
    $('key-limit').value = item?.spendingLimit ?? ''
    $('key-unit').value = item?.limitUnit || 'credits'
    const expiry = $('key-expiry')
    expiry.value = ''
    if (item?.expiresAt) {
      const d = new Date(item.expiresAt)
      expiry.value = new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 19)
    }
    expiry.dataset.original = expiry.value
    const bindings = $('key-bindings')
    bindings.replaceChildren()
    const previous = item?.boundCredentialIds || []
    for (const id of new Set([...previous, ...accounts.keys()])) {
      const label = node('label', '')
      const box = document.createElement('input')
      box.type = 'checkbox'
      box.value = id
      box.checked = previous.includes(id)
      label.append(box, accounts.get(id) || '账号已删除，请取消勾选并重新绑定')
      bindings.append(label)
    }
    editor.showModal()
    $('key-name').focus()
  }

  async function perform(task) {
    if (busy) return
    busy = true
    const error = editor.open ? $('key-edit-error') : $('keys-error')
    error.textContent = ''
    const controls = document.querySelectorAll('#key-panel button:enabled, #key-form button:enabled')
    controls.forEach(b => { b.disabled = true })
    const {signal} = controller
    try {
      await task(signal)
    } catch (err) {
      if (!signal.aborted) error.textContent = err.message
    } finally {
      busy = false
      controls.forEach(b => { b.disabled = false })
    }
  }

  function refresh() {
    if (!panel.open) return
    return perform(async signal => {
      const data = await api('/api-keys', 'GET', undefined, signal)
      if (signal.aborted) return
      rows = data.keys
      renderKeys()
    })
  }

  function update(path, method, body) {
    return perform(async signal => {
      const result = await api('/api-keys' + path, method, JSON.stringify(body), signal)
      if (signal.aborted) return
      if (editor.open) editor.close()
      if (result.key) {
        $('new-secret').value = result.key
        $('secret-copy').textContent = '复制密钥'
        reveal.showModal()
        $('new-secret').select()
        $('keys-search').value = $('keys-filter').value = ''
      }
      if (result.item) {
        const index = rows.findIndex(r => r.id === result.item.id)
        if (index < 0) rows.unshift(result.item)
        else rows[index] = result.item
      } else rows = rows.filter(r => '/' + r.id !== path)
      renderKeys()
    })
  }

  $('key-form').onsubmit = event => {
    event.preventDefault()
    const expiry = $('key-expiry')
    const policy = {name: $('key-name').value.trim(), limitUnit: $('key-unit').value,
      spendingLimit: $('key-limit').value ? $('key-limit').valueAsNumber : null,
      boundCredentialIds: Array.from($('key-bindings').querySelectorAll(':checked'), box => box.value)}
    if (expiry.value !== expiry.dataset.original) {
      policy.expiresAt = expiry.value ? new Date(expiry.value).toISOString() : null
    }
    const save = () => update(editing ? '/' + editing.id : '', editing ? 'PUT' : 'POST', policy)
    if (editing && scope(editing).length && !policy.boundCredentialIds.length) {
      confirmChange('取消绑定', '取消所有绑定后，该密钥将使用全局账号池。', save)
    } else save()
  }

  async function copy(button, text) {
    const original = button.textContent
    try {
      await navigator.clipboard.writeText(text)
      button.textContent = '已复制'
    } catch { button.textContent = '请手动复制' }
    setTimeout(() => { button.textContent = original }, 1400)
  }

  $('keys-url').textContent = location.origin + '/v1'
  $('keys-copy-url').onclick = () => copy($('keys-copy-url'), $('keys-url').textContent)
  $('secret-copy').onclick = () => copy($('secret-copy'), $('new-secret').value)
  $('secret-close').onclick = () => reveal.close()
  reveal.onclose = () => { $('new-secret').value = '' }
  $('open-keys').onclick = () => {
    controller = new AbortController()
    panel.showModal()
    refresh()
  }
  panel.oncancel = editor.oncancel = event => { if (busy) event.preventDefault() }
  $('keys-close').onclick = () => panel.close()
  $('keys-refresh').onclick = refresh
  $('keys-create').onclick = () => edit(null)
  $('keys-search').oninput = $('keys-filter').onchange = renderKeys
  $('key-cancel').onclick = () => editor.close()
  $('usage-close').onclick = () => $('key-usage').close()
  return {setAccounts, reset, refresh}
})()
