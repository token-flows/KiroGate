'use strict'

// The proxy emits one JSON data line per event. HTTP chunks may split a UTF-8
// character, a JSON line, or the final metering event and [DONE] marker.
async function readCompletion(response, onChunk) {
  if (!response.body || !response.headers.get('content-type')?.includes('text/event-stream')) {
    throw Error('未收到流式回复，请检查服务和反向代理。')
  }
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader()
  let pending = ''
  try {
    while (true) {
      const {value, done} = await reader.read()
      if (done) throw Error('连接提前断开，回复可能不完整。')
      const lines = (pending + value).split('\n')
      pending = lines.pop()
      for (const line of lines) {
        if (!line.startsWith('data:')) continue
        const data = line.slice(5).trim()
        if (data === '[DONE]') return
        const chunk = JSON.parse(data)
        if (chunk.error) throw Object.assign(Error(chunk.error.message), {code: chunk.error.code})
        onChunk(chunk)
      }
    }
  } finally {
    await reader.cancel().catch(() => {})
  }
}

const playground = (() => {
  const dialog = $('playground'), account = $('chat-account'), model = $('chat-model')
  const transcript = $('transcript'), input = $('prompt'), effort = $('effort')
  const mobile = matchMedia('(max-width:760px)')
  // Deliberately keep drafts, messages and files in memory, separate per identity.
  let sessions = [], current, discovery, generation, reading = false
  let dirty = false, testingKey = null

  function setAccounts(choices, active) {
    const selected = account.value
    account.replaceChildren(...choices.map(({id, name, disabledReason}) => {
      const label = name || '账号 ' + id.slice(0, 6)
      const option = new Option(label + (disabledReason ? ' · 不可用' : id === active ? ' · 首选' : ''), id || 'cli')
      option.disabled = !!disabledReason
      return option
    }))
    if (selected) account.value = selected
    sessions = sessions.filter(s => s.account.startsWith('key:') || choices.some(c => (c.id || 'cli') === s.account))
    if (!dialog.open && !sessions.includes(current)) current = null
  }

  function historyVisible(show) {
    $('history').hidden = !show
    $('history-toggle').setAttribute('aria-expanded', String(show))
  }

  function controls() {
    const busy = !!generation || reading
    const ready = !!model.value && !busy
    for (const id of ['chat-account', 'new-chat', 'quick-new', 'chat-reload', 'effort', 'attach', 'rename-chat', 'pin-chat', 'delete-chat', 'clear-chats']) {
      $(id).disabled = busy
    }
    account.hidden = !!testingKey
    account.disabled = busy || !!testingKey
    model.disabled = busy || !model.options[0]?.value
    input.disabled = !!generation
    $('send').hidden = !!generation
    $('send').disabled = !ready || !(input.value.trim() || current.files.length)
    $('stop').hidden = !generation
    for (const button of $('sessions').querySelectorAll('button')) button.disabled = busy
    for (const button of $('attachments').querySelectorAll('button')) button.disabled = busy
    for (const button of $('messages').querySelectorAll('.retry')) button.disabled = !ready
  }

  function errorText(err) {
    const messages = {
      server_busy: '并发已满，请稍后重试。', kiro_rate_limit: '账号已被限流，请稍后重试。',
      key_busy: '此密钥有尚未结算的请求，请稍后重试。', key_exhausted: '此密钥的累计额度已用尽。',
      accounts_busy: '可用账号均已达到 RPM 或并发上限，请稍后再试。',
      accounts_depleted: '账号额度已用尽或达到保留底线。', accounts_disabled: '没有可用账号，请检查调度设置。',
      key_disabled: '此密钥已禁用。', key_expired: '此密钥已过期。', key_unbound: '此密钥没有可用的绑定账号。',
      kiro_auth_required: '账号未登录或令牌失效，请检查该账号的登录状态。',
      model_not_found: '该账号当前无法使用此模型，请刷新模型列表。',
      kiro_timeout: '请求超时，请重试或缩短对话。',
      kiro_error: 'Kiro 请求失败，请检查账号状态和服务日志。',
      request_too_large: '对话内容超过 24 MiB，请新建对话或减少附件。'
    }
    if (err.code === 'unsupported_capability' && err.message.includes('reasoning_effort')) {
      return '此模型不支持所选思考力度，请改为默认后重新生成。'
    }
    return messages[err.code] || err.message || '请求失败，请重试。'
  }

  const base = () => testingKey ? `/api-keys/${testingKey.id}` : `/playground/${encodeURIComponent(account.value)}`
  const historyID = () => testingKey ? 'key:' + testingKey.id : account.value
  async function loadModels() {
    discovery?.abort()
    discovery = new AbortController()
    const {signal} = discovery
    const id = account.value
    const status = $('model-status')
    status.textContent = '正在获取 ACP 可用模型…'
    model.replaceChildren(new Option('加载模型中…', ''))
    controls()
    // Only offer IDs the CLI actually accepts. Pricing is optional enrichment
    // from the account catalog; a catalog outage must not block a test.
    let details = new Map()
    function annotate() {
      for (const option of model.options) {
        const info = details.get(option.value)
        if (!info) continue
        const parts = [option.value]
        if (info.rateMultiplier != null) parts.push(info.rateMultiplier + '×')
        if (info.supportedInputTypes?.includes('IMAGE')) parts.push('图片')
        option.textContent = parts.join(' · ')
      }
    }
    if (id !== 'cli' && !testingKey) {
      api(`/accounts/${encodeURIComponent(id)}/models`, 'GET', undefined, signal).then(({models}) => {
        if (signal.aborted) return
        details = new Map(models.map(m => [m.modelId, m]))
        annotate()
      }).catch(() => {})
    }
    try {
      const {data} = await api(base() + '/models', 'GET', undefined, signal)
      if (signal.aborted) return
      if (!data.length) throw Error('账号未返回可用模型。')
      model.replaceChildren(...data.map(({id}) => new Option(id, id)))
      annotate()
      status.textContent = ''
      restoreModel()
    } catch (err) {
      if (signal.aborted) return
      model.replaceChildren(new Option('暂无模型', ''))
      status.textContent = errorText(err) + ' 可点击 ↻ 重试。'
    } finally {
      if (!signal.aborted) controls()
    }
  }

  function restoreModel() {
    if (!model.options[0]?.value) return
    $('model-status').textContent = ''
    model.value = current.model || model.options[0].value
    if (model.value) {
      current.model = model.value
    } else {
      $('model-status').textContent = `当前 ACP 会话不支持 ${current.model}，请手动选择可用模型。`
    }
    effort.value = current.effort
  }

  function renderHistory() {
    const query = $('chat-search').value.trim().toLowerCase()
    const list = $('sessions')
    list.replaceChildren()
    const mine = sessions.filter(s => s.account === historyID())
    for (const session of mine.sort((a, b) => Number(b.pinned) - Number(a.pinned))) {
      if (query && !session.title.toLowerCase().includes(query) && !session.turns.some(t =>
        t.question.toLowerCase().includes(query) || t.answer.toLowerCase().includes(query))) continue
      const button = node('button', (session.pinned ? '置顶 · ' : '') + session.title)
      button.title = session.title
      button.setAttribute('aria-current', String(session === current))
      button.disabled = !!generation || reading
      button.onclick = () => select(session)
      list.append(button)
    }
    if (!list.childElementCount) list.append(node('small', query ? '没有匹配的对话' : '发送后会在这里显示对话。'))
    $('clear-chats').hidden = !mine.length
    $('session-title').textContent = current.title || '新对话'
    $('pin-chat').textContent = current.pinned ? '取消置顶' : '置顶'
    for (const id of ['pin-chat', 'delete-chat', 'rename-chat']) $(id).hidden = !current.turns.length
  }

  function select(session) {
    if (mobile.matches) historyVisible(false)
    current = session || {id: crypto.randomUUID(), account: historyID(), title: '', pinned: false, turns: [], files: [], draft: '', model: model.value, effort: ''}
    input.value = current.draft
    effort.value = current.effort
    $('chat-error').textContent = ''
    restoreModel()
    renderHistory()
    renderFiles()
    renderMessages()
    resize()
    controls()
    if (!mobile.matches) input.focus()
  }

  function switchAccount(requestedModel) {
    $('chat-search').value = ''
    model.replaceChildren()
    // Testing from the catalog starts a fresh conversation; never send an
    // earlier test's context to a newly selected model by accident.
    select(requestedModel ? null : sessions.find(s => s.account === historyID()))
    if (requestedModel) current.model = requestedModel
    loadModels()
  }

  function open(id, requestedModel, testKey = null) {
    testingKey = testKey
    account.value = id || 'cli'
    $('chat-key-name').hidden = !testKey
    $('chat-key-name').textContent = testKey ? '自动调度 · 计入密钥：' + testKey.name : ''
    $('chat-close').textContent = testKey ? '返回密钥' : '返回管理'
    dialog.showModal()
    historyVisible(!mobile.matches)
    switchAccount(requestedModel)
  }

  function close() {
    discovery?.abort()
    generation?.abort()
    dialog.close()
    const wasKeyTest = !!testingKey
    testingKey = null
    $('chat-key-name').textContent = ''
    if (wasKeyTest && key) keyPanel.refresh()
    if (dirty && key) {
      dirty = false
      run(async () => render(await api()))
    }
  }

  function reset() {
    dirty = false
    close()
    generation = current = null
    sessions = []
    for (const id of ['sessions', 'messages', 'attachments', 'chat-account', 'chat-model', 'session-title', 'chat-error', 'model-status']) {
      $(id).replaceChildren()
    }
    input.value = $('chat-search').value = $('chat-files').value = ''
  }

  function copyButton(text) {
    const button = node('button', '复制', 'quiet')
    button.onclick = async () => {
      try {
        await navigator.clipboard.writeText(text)
        button.textContent = '已复制'
      } catch {
        button.textContent = '请手动复制'
      }
      setTimeout(() => { button.textContent = '复制' }, 1600)
    }
    return button
  }

  // Use text nodes even for Markdown. Model output cannot supply HTML, links
  // or remote images that would execute or send requests from the admin page.
  function formatAnswer(el, text) {
    const parts = text.split(/^```[^\n]*\n?/m)
    el.replaceChildren()
    parts.forEach((part, i) => {
      if (i % 2) {
        el.append(node('pre', part.replace(/\n$/, '')))
        return
      }
      for (const token of part.split(/(`[^`\n]+`|\*\*[^*\n]+\*\*)/g)) {
        if (token.length > 2 && token.startsWith('`') && token.endsWith('`')) el.append(node('code', token.slice(1, -1)))
        else if (token.length > 4 && token.startsWith('**') && token.endsWith('**')) el.append(node('strong', token.slice(2, -2)))
        else el.append(token)
      }
    })
  }

  function image(file) {
    const img = document.createElement('img')
    img.alt = file.name
    img.src = file.data
    return img
  }

  function renderMessages(scroll = true) {
    $('welcome').hidden = current.turns.length > 0
    const messages = $('messages')
    messages.replaceChildren()
    for (const turn of current.turns) {
      const user = node('div', '', 'turn user')
      user.append(node('div', turn.question, 'content'))
      for (const file of turn.files) {
        if (file.image) user.append(image(file))
        else {
          const details = node('details', '')
          details.append(node('summary', file.name), node('pre', file.data))
          user.append(details)
        }
      }
      const reply = node('div', '', 'turn')
      const info = node('div', '', 'message-info')
      info.append(node('strong', turn.model))
      if (turn.effort) info.append(node('span', turn.effort))
      if (turn.accountName) info.append(node('span', '账号：' + turn.accountName))
      const body = node('div', '', 'content')
      if (turn.status === 'streaming') info.append(node('span', '正在生成…', 'pending'))
      else formatAnswer(body, turn.answer)
      const footer = node('div', '', 'message-info')
      if (turn.credits != null) footer.append(node('span', `${turn.credits} 积分`, 'cost'))
      const meta = turn.metering
      if (meta?.session_ref) {
        const mode = {new: '新建', warm: '进程复用', restored: '会话恢复'}[meta.session_mode]
        info.append(node('span', `ACP ${meta.session_ref} · 第 ${meta.session_turn} 轮 · ${mode}`, 'session-ref'))
      } else if (turn.session) footer.append(node('span', turn.session === 'reused' ? 'ACP 会话已复用' : 'ACP 新会话'))
      if (turn.usage) {
        const delta = meta?.delta_input_tokens != null ? ` · 本轮发送约 ${meta.delta_input_tokens}` : ''
        footer.append(node('span', `总输入 ${turn.usage.prompt_tokens}${delta} · 输出 ${turn.usage.completion_tokens} Tokens${meta?.tokens_estimated ? '（估算）' : ''}`))
      }
      if (turn.status === 'done') {
        footer.append(node('span', cacheLabel(turn.usage?.prompt_tokens_details?.cached_tokens, turn.usage?.prompt_tokens, meta?.cache_source)))
      }
      if (turn.elapsed != null) footer.append(node('span', `耗时 ${turn.elapsed} s`))
      if (turn.answer && turn.status !== 'streaming') footer.append(copyButton(turn.answer))
      if (turn === current.turns.at(-1) && turn.status !== 'streaming') {
        const retry = node('button', '重新生成', 'quiet retry')
        retry.onclick = () => send(true)
        footer.append(retry)
      }
      reply.append(info, body)
      if (turn.note) reply.append(node('small', turn.note, turn.status === 'error' ? 'error' : ''))
      reply.append(footer)
      messages.append(user, reply)
    }
    if (scroll) transcript.scrollTop = transcript.scrollHeight
  }

  function renderFiles() {
    const list = $('attachments')
    list.replaceChildren()
    for (const file of current.files) {
      const remove = node('button', file.name + ' ×')
      remove.type = 'button'
      remove.title = '移除 ' + file.name
      if (file.image) remove.prepend(image(file))
      remove.onclick = () => {
        current.files = current.files.filter(f => f !== file)
        renderFiles()
        controls()
      }
      list.append(remove)
    }
  }

  async function readFile(file) {
    if (/^image\/(png|jpeg|webp|gif)$/.test(file.type)) {
      if (file.size >= 10000000) throw Error('每张图片必须小于 10 MB。')
      const data = await new Promise((resolve, reject) => {
        const reader = new FileReader()
        reader.onload = () => resolve(reader.result)
        reader.onerror = () => reject(Error('无法读取图片。'))
        reader.readAsDataURL(file)
      })
      return {name: file.name, size: file.size, data, image: true}
    }
    if (file.type.startsWith('image/') || file.type === 'application/pdf' || file.size > 256 * 1024) {
      throw Error('仅支持 PNG、JPEG、GIF、WebP 及 256 KiB 内的 UTF-8 文本文件。')
    }
    const bytes = await file.arrayBuffer()
    let data
    try { data = new TextDecoder('utf-8', {fatal: true}).decode(bytes) } catch { data = '' }
    if (!data || data.includes('\0')) throw Error('文件为空或不是 UTF-8 文本。')
    return {name: file.name, data}
  }

  async function attach(files) {
    if (generation || reading || !files.length) return
    const session = current
    reading = true
    controls()
    $('chat-error').textContent = ''
    try {
      if (session.files.length + files.length > 5) throw Error('每条消息最多添加 5 个附件。')
      const added = await Promise.all(files.map(readFile))
      if (current === session) {
        session.files.push(...added)
        renderFiles()
      }
    } catch (err) {
      if (current === session) $('chat-error').textContent = err.message
    } finally {
      reading = false
      if (current) controls()
    }
  }

  function requestBody(turns, next) {
    const messages = []
    let count = 0, bytes = 0
    function addQuestion({question, files}) {
      const parts = []
      if (question) parts.push({type: 'text', text: question})
      for (const file of files) {
        if (file.image) {
          count++
          bytes += file.size
          parts.push({type: 'image_url', image_url: {url: file.data}})
        } else parts.push({type: 'text', text: `\n\n文件：${file.name}\n${file.data}`})
      }
      messages.push({role: 'user', content: files.length ? parts : question})
    }
    for (const turn of turns) {
      if (turn.status !== 'done' || !turn.answer.trim()) continue
      addQuestion(turn)
      messages.push({role: 'assistant', content: turn.answer})
    }
    addQuestion(next)
    if (count > 10 || bytes > 16 * 1024 * 1024) throw Error('含历史消息最多 10 张图片、共 16 MiB。请移除图片或新建对话。')
    const body = JSON.stringify({messages, model: next.model, prompt_cache_key: current.id, reasoning_effort: next.effort || undefined,
      stream: true, stream_options: {include_usage: true}})
    if (new Blob([body]).size > 24 * 1024 * 1024) throw Error('对话超过 24 MiB，请新建对话或减少附件。')
    return body
  }

  function nearEnd() {
    return transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight < 70
  }

  async function send(retry) {
    if (generation || reading || !model.value || model.disabled || (!retry && $('send').disabled)) return
    const last = current.turns.at(-1)
    const turn = {question: retry ? last.question : input.value.trim(), files: retry ? last.files : current.files,
      model: model.value, effort: effort.value, answer: '', status: 'streaming'}
    let body
    try {
      body = requestBody(retry ? current.turns.slice(0, -1) : current.turns, turn)
    } catch (err) {
      $('chat-error').textContent = err.message
      return
    }
    const started = performance.now()
    const controller = new AbortController()
    generation = controller
    $('chat-error').textContent = ''
    if (retry) current.turns.pop()
    else {
      current.files = []
      input.value = current.draft = ''
      resize()
      renderFiles()
    }
    current.turns.push(turn)
    if (!current.title) current.title = (turn.question || turn.files[0].name).slice(0, 60)
    sessions = [current, ...sessions.filter(s => s !== current)]
    $('chat-search').value = ''
    renderHistory()
    controls()
    renderMessages()
    const reply = $('messages').lastElementChild
    const text = document.createTextNode('')
    reply.querySelector('.content').append(text)
    if (testingKey || account.value !== 'cli') {
      if (testingKey) balances.clear()
      else balances.delete(account.value)
      dirty = true
    }
    try {
      const res = await adminRequest(base() + '/chat/completions', 'POST', body, controller.signal)
      turn.session = res.headers.get('X-Kiro-Session')
      const chosen = res.headers.get('X-Kiro-Account-ID')
      if (chosen) turn.accountName = Array.from(account.options).find(opt => opt.value === chosen)?.label.split(' · ')[0] || chosen
      await readCompletion(res, chunk => {
        if (controller.signal.aborted) return
        const choice = chunk.choices?.[0]
        const delta = choice?.delta?.content
        if (delta) {
          const follow = nearEnd()
          turn.answer += delta
          text.appendData(delta)
          if (follow) transcript.scrollTop = transcript.scrollHeight
        }
        if (chunk.usage) turn.usage = chunk.usage
        if (chunk.kiro_usage) turn.metering = chunk.kiro_usage
        if (chunk.kiro_credits != null) turn.credits = chunk.kiro_credits
        if (choice?.finish_reason === 'length') turn.note = '回复达到长度上限。'
        if (choice?.finish_reason === 'content_filter') turn.note = '模型拒绝了本次请求。'
      })
      controller.signal.throwIfAborted()
      turn.status = 'done'
      if (!turn.answer && !turn.note) turn.note = '模型未返回文字。'
    } catch (err) {
      turn.status = controller.signal.aborted ? 'stopped' : 'error'
      turn.note = controller.signal.aborted ? '已停止生成' : errorText(err)
    } finally {
      turn.elapsed = ((performance.now() - started) / 1000).toFixed(2)
      if (generation === controller) {
        generation = null
        renderMessages(nearEnd())
        controls()
        if (dialog.open && !mobile.matches) input.focus()
      }
    }
  }

  function resize() {
    input.style.height = 'auto'
    input.style.height = input.scrollHeight + 'px'
  }

  account.onchange = () => switchAccount()
  $('chat-reload').onclick = loadModels
  model.onchange = () => {
    current.model = model.value
    effort.value = current.effort = ''
    $('model-status').textContent = ''
    controls()
  }
  effort.onchange = () => { current.effort = effort.value }
  $('history-toggle').onclick = () => historyVisible($('history').hidden)
  mobile.onchange = () => historyVisible(!mobile.matches)
  $('chat-search').oninput = renderHistory
  $('new-chat').onclick = $('quick-new').onclick = () => { $('chat-search').value = ''; select(null) }
  $('rename-chat').onclick = () => {
    const title = window.prompt('修改对话标题', current.title)?.trim()
    if (title) { current.title = title.slice(0, 120); renderHistory() }
  }
  $('pin-chat').onclick = () => { current.pinned = !current.pinned; renderHistory() }
  $('delete-chat').onclick = () => {
    if (!confirm(`删除「${current.title}」？`)) return
    sessions = sessions.filter(s => s !== current)
    select(sessions.find(s => s.account === historyID()))
  }
  $('clear-chats').onclick = () => {
    if (!confirm('清空此账号下的全部测试对话？')) return
    sessions = sessions.filter(s => s.account !== historyID())
    select(null)
  }
  $('attach').onclick = () => $('chat-files').click()
  $('chat-files').onchange = event => {
    attach(Array.from(event.target.files))
    event.target.value = ''
  }
  $('composer').ondragover = event => { event.preventDefault(); $('composer').classList.add('over') }
  $('composer').ondragleave = () => $('composer').classList.remove('over')
  $('composer').ondrop = event => {
    event.preventDefault()
    $('composer').classList.remove('over')
    attach(Array.from(event.dataTransfer.files))
  }
  input.onpaste = event => {
    if (!event.clipboardData.files.length) return
    event.preventDefault()
    attach(Array.from(event.clipboardData.files))
  }
  for (const example of document.querySelectorAll('.examples button')) {
    example.onclick = () => { input.value = example.textContent; input.oninput(); input.focus() }
  }
  input.oninput = () => { current.draft = input.value; resize(); controls() }
  input.onkeydown = event => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing && event.keyCode !== 229) {
      event.preventDefault()
      send(false)
    }
  }
  $('composer').onsubmit = event => { event.preventDefault(); send(false) }
  $('stop').onclick = () => generation?.abort()
  $('chat-close').onclick = close
  dialog.oncancel = event => { event.preventDefault(); close() }
  return {open, reset, setAccounts}
})()
