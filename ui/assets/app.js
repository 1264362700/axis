(() => {
  const $ = (id) => document.getElementById(id);

  const state = {
    sessions: [],
    currentSessionId: null,
    attachments: [],
    busy: false,
    abortCtrl: null,
    pendingDeleteId: null,
    pendingRenameId: null,
    archivedOpen: false,
    pendingConfirmId: null,
    pendingAskId: null,
    pendingAskQuestions: [],
    pendingPlanId: null,
    theme: localStorage.getItem('goagent_theme') || 'dark',
    autoScroll: true,
    userTurnCount: 0,
    queuedCount: 0,
    models: [],
    currentModel: '',
    permissionMode: 'ask',
    fastL1Granted: false,
    confirmTier: '',
    confirmReason: '',
    riskyTools: [],
    sessionAllowed: [],
    projects: [],
    workspaceFiles: [],
    workdir: '',
    currentPreviewPath: '',
    mentionMode: null, // 'file' | 'slash' | null
    mentionStartIdx: -1,
    mentionItems: [],
    mentionActiveIdx: 0,
  };

  const SLASH_COMMANDS = [
    { name: '/plan', desc: '切换为只读规划模式 (Read-Only)', action: () => setPermissionMode('readonly') },
    { name: '/ask', desc: '切换为人工审批模式 (Ask)', action: () => setPermissionMode('ask') },
    { name: '/fast', desc: '切换为快速审查模式 (Fast)：首次确认后自动放行非高危', action: () => setPermissionMode('fast') },
    { name: '/auto', desc: '切换为自动放行模式 (Auto)', action: () => setPermissionMode('auto') },
    { name: '/review', desc: '审查当前 Git 变更与潜在风险', prompt: '请先调用 run_command 执行 git diff 或查看变更文件，然后对当前改动做严格的代码审查。' },
    { name: '/test', desc: '运行全量 go test ./... 并分析结果', prompt: '请运行 go test ./... 并汇报测试结果，如有失败请定位原因。' },
    { name: '/clear', desc: '清空当前上下文并新建会话', action: () => triggerNewSessionModal() },
  ];

  const SUN_SVG = '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>';
  const MOON_SVG = '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>';

  function applyTheme(theme) {
    state.theme = theme;
    document.documentElement.setAttribute('data-theme', theme);
    localStorage.setItem('goagent_theme', theme);
    // 按钮显示"点击后将切换到的主题"：深色时给太阳+浅色，浅色时给月亮+深色
    const toLight = theme === 'dark';
    const icon = $('themeIcon'), label = $('themeLabel'), btn = $('btnTheme');
    if (icon) icon.innerHTML = toLight ? SUN_SVG : MOON_SVG;
    if (label) label.textContent = toLight ? '浅色' : '深色';
    if (btn) btn.title = toLight ? '切换到浅色主题' : '切换到深色主题';
  }

  function toast(msg, kind = 'info') {
    const container = $('toastContainer');
    const el = document.createElement('div');
    el.className = `toast ${kind}`;
    el.textContent = msg;
    container.appendChild(el);
    setTimeout(() => {
      el.style.opacity = '0';
      el.style.transition = 'opacity 0.2s ease';
      setTimeout(() => el.remove(), 220);
    }, 2400);
  }

  function escapeHtml(text) {
    const div = document.createElement('div');
    div.textContent = text == null ? '' : String(text);
    return div.innerHTML;
  }

  function highlightCode(rawCode, lang) {
    const escaped = escapeHtml(rawCode);
    const l = (lang || '').toLowerCase();
    if (l === 'text' || l === 'txt' || l === 'plain') return escaped;
    const tokenRe = /(&quot;(?:\\.|[^&]|&(?!quot;))*?&quot;|&#39;(?:\\.|[^&]|&(?!#39;))*?&#39;|`[^`]*`|\/\/[^\n]*|#[^\n]*|\/\*[\s\S]*?\*\/|\b(?:func|return|if|else|for|range|switch|case|default|break|continue|struct|interface|type|package|import|var|const|defer|go|select|chan|map|make|new|len|cap|append|nil|true|false|err|error|string|int|int64|float64|bool|byte|any|context|async|await|function|let|export|from|class|extends|try|catch|finally|throw|def|elif|pass|with|as|lambda|yield|None|True|False|SELECT|FROM|WHERE|INSERT|UPDATE|DELETE|JOIN|AND|OR)\b|\b\d+(?:\.\d+)?\b|\b[A-Z][A-Za-z0-9_]*\b)/g;

    return escaped.replace(tokenRe, (m) => {
      if (m.startsWith('//') || m.startsWith('#') || m.startsWith('/*')) return `<span class="tok-com">${m}</span>`;
      if (m.startsWith('&quot;') || m.startsWith('&#39;') || m.startsWith('`')) return `<span class="tok-str">${m}</span>`;
      if (/^\d/.test(m)) return `<span class="tok-num">${m}</span>`;
      if (/^[A-Z]/.test(m)) return `<span class="tok-type">${m}</span>`;
      return `<span class="tok-kw">${m}</span>`;
    });
  }

  function renderDiffHtml(diffText) {
    const lines = String(diffText || '').replace(/\r\n/g, '\n').split('\n');
    const html = lines.map((line) => {
      let cls = 'diff-line';
      if (line.startsWith('+') && !line.startsWith('+++')) cls += ' add';
      else if (line.startsWith('-') && !line.startsWith('---')) cls += ' del';
      else if (line.startsWith('@@') || line.startsWith('---') || line.startsWith('+++')) cls += ' hunk';
      return `<div class="${cls}">${escapeHtml(line)}</div>`;
    }).join('');
    return `<div class="diff-view">${html}</div>`;
  }

  function renderMarkdown(raw, isStreaming = false) {
    if (!raw) return '';
    let text = String(raw).replace(/\r\n/g, '\n');
    if (isStreaming) {
      const fenceMatches = text.match(/```/g);
      if (fenceMatches && fenceMatches.length % 2 === 1) text += '\n```';
    }

    const codeBlocks = [];
    text = text.replace(/```([a-zA-Z0-9_+-]*)\n([\s\S]*?)```/g, (_, lang, code) => {
      const idx = codeBlocks.length;
      const l = (lang || '').toLowerCase();
      if (l === 'diff') {
        codeBlocks.push(renderDiffHtml(code.replace(/\n$/, '')));
      } else {
        const safeLang = escapeHtml(lang || 'text');
        const highlighted = highlightCode(code.replace(/\n$/, ''), lang);
        codeBlocks.push(
          `<pre><div class="code-head"><span>${safeLang}</span><button class="code-copy" type="button" title="复制代码"><svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg></button></div><code>${highlighted}</code></pre>`
        );
      }
      return `\u0000CODEBLOCK_${idx}\u0000`;
    });

    const lines = text.split('\n');
    const out = [];
    let inUl = false, inOl = false, inTable = false;
    const closeLists = () => { if (inUl) { out.push('</ul>'); inUl = false; } if (inOl) { out.push('</ol>'); inOl = false; } };
    const closeTable = () => { if (inTable) { out.push('</tbody></table>'); inTable = false; } };

    const inlineFormat = (s) => {
      let h = escapeHtml(s);
      h = h.replace(/`([^`]+)`/g, '<code>$1</code>');
      h = h.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
      h = h.replace(/\*([^*]+)\*/g, '<em>$1</em>');
      h = h.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener">$1</a>');
      return h;
    };

    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      const cbMatch = line.match(/^\u0000CODEBLOCK_(\d+)\u0000$/);
      if (cbMatch) { closeLists(); closeTable(); out.push(codeBlocks[Number(cbMatch[1])]); continue; }
      if (line.trim().startsWith('|') && line.trim().endsWith('|')) {
        closeLists();
        const cells = line.trim().slice(1, -1).split('|').map((c) => c.trim());
        const nextLine = (lines[i + 1] || '').trim();
        if (!inTable && /^\|?[\s:-]+\|/.test(nextLine)) {
          out.push('<table><thead><tr>' + cells.map((c) => `<th>${inlineFormat(c)}</th>`).join('') + '</tr></thead><tbody>');
          inTable = true; i++; continue;
        }
        if (inTable) { out.push('<tr>' + cells.map((c) => `<td>${inlineFormat(c)}</td>`).join('') + '</tr>'); continue; }
      } else { closeTable(); }
      const hMatch = line.match(/^(#{1,3})\s+(.+)$/);
      if (hMatch) { closeLists(); out.push(`<h${hMatch[1].length}>${inlineFormat(hMatch[2])}</h${hMatch[1].length}>`); continue; }
      if (line.startsWith('> ')) { closeLists(); out.push(`<blockquote>${inlineFormat(line.slice(2))}</blockquote>`); continue; }
      const ulMatch = line.match(/^\s*[-*]\s+(.+)$/);
      if (ulMatch) { if (inOl) { out.push('</ol>'); inOl = false; } if (!inUl) { out.push('<ul>'); inUl = true; } out.push(`<li>${inlineFormat(ulMatch[1])}</li>`); continue; }
      const olMatch = line.match(/^\s*\d+\.\s+(.+)$/);
      if (olMatch) { if (inUl) { out.push('</ul>'); inUl = false; } if (!inOl) { out.push('<ol>'); inOl = true; } out.push(`<li>${inlineFormat(olMatch[1])}</li>`); continue; }
      closeLists();
      if (line.trim() === '') continue;
      out.push(`<p>${inlineFormat(line)}</p>`);
    }
    closeLists(); closeTable();
    return out.join('').replace(/\u0000CODEBLOCK_(\d+)\u0000/g, (_, idx) => codeBlocks[Number(idx)]);
  }

  // 智能滚动
  const chatScroll = $('chatScroll');
  function isNearBottom() { return chatScroll.scrollHeight - chatScroll.scrollTop - chatScroll.clientHeight < 90; }
  function maybeScrollToBottom(force = false) { if (force || state.autoScroll) chatScroll.scrollTop = chatScroll.scrollHeight; }
  chatScroll.addEventListener('scroll', () => {
    const near = isNearBottom();
    state.autoScroll = near;
    $('btnScrollBottom').hidden = near;
  });
  $('btnScrollBottom').addEventListener('click', () => {
    state.autoScroll = true;
    chatScroll.scrollTo({ top: chatScroll.scrollHeight, behavior: 'smooth' });
  });

  // 60fps SmoothStreamer
  function createSmoothStreamer(onRender, onDone) {
    let pending = '', displayed = '', rafId = null, streamEnded = false, finished = false;
    const tick = () => {
      rafId = null;
      if (pending.length > 0) {
        const step = streamEnded ? Math.max(4, Math.ceil(pending.length / 4)) : Math.max(1, Math.min(24, Math.ceil(pending.length / 7)));
        displayed += pending.slice(0, step);
        pending = pending.slice(step);
        onRender(displayed, true);
      }
      if (pending.length > 0) rafId = requestAnimationFrame(tick);
      else if (streamEnded && !finished) { finished = true; onRender(displayed, false); if (onDone) onDone(displayed); }
    };
    return {
      push(chunk) { if (!chunk) return; pending += chunk; if (!rafId) rafId = requestAnimationFrame(tick); },
      end() {
        streamEnded = true;
        if (!rafId) {
          if (pending.length > 0) rafId = requestAnimationFrame(tick);
          else if (!finished) { finished = true; onRender(displayed, false); if (onDone) onDone(displayed); }
        }
      },
      abort() {
        if (rafId) cancelAnimationFrame(rafId);
        rafId = null;
        if (!finished) { finished = true; displayed += pending; pending = ''; onRender(displayed, false); if (onDone) onDone(displayed); }
      },
      flush() {
        if (rafId) cancelAnimationFrame(rafId);
        rafId = null;
        streamEnded = true;
        if (!finished) { finished = true; displayed += pending; pending = ''; onRender(displayed, false); if (onDone) onDone(displayed); }
      },
    };
  }

  function hideWelcome() { const w = $('welcomeScreen'); if (w) w.style.display = 'none'; }
  function showWelcome() { const w = $('welcomeScreen'); if (w) w.style.display = ''; }
  function clearChatMessages() {
    const container = $('chatContainer');
    Array.from(container.children).forEach((c) => { if (c.id !== 'welcomeScreen') c.remove(); });
    state.userTurnCount = 0;
    renderLiveSteps([]);
    showWelcome();
  }

  function appendUserMessage(text, attachments = [], explicitTurnIdx = null) {
    hideWelcome();
    state.autoScroll = true;
    const turnIdx = explicitTurnIdx !== null ? explicitTurnIdx : state.userTurnCount;
    if (explicitTurnIdx === null) state.userTurnCount++;
    else state.userTurnCount = Math.max(state.userTurnCount, explicitTurnIdx + 1);

    const row = document.createElement('div');
    row.className = 'msg-row user';
    const bubble = document.createElement('div');
    bubble.className = 'msg-bubble';
    if (attachments.length > 0) {
      const tags = document.createElement('div');
      tags.className = 'msg-att-tags';
      attachments.forEach((a) => {
        const tag = document.createElement('span');
        tag.className = 'msg-att-tag';
        tag.textContent = a.name || '附件';
        tags.appendChild(tag);
      });
      bubble.appendChild(tags);
    }
    const txt = document.createElement('div');
    txt.textContent = text;
    bubble.appendChild(txt);
    row.appendChild(bubble);

    const actions = document.createElement('div');
    actions.className = 'msg-actions';
    actions.innerHTML = `
      <button class="msg-act-btn act-rewind" type="button" title="回退并编辑"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7v6h6"/><path d="M21 17a9 9 0 0 0-9-9 9 9 0 0 0-6 2.3L3 13"/></svg></button>
      <button class="msg-act-btn act-copy-user" type="button" title="复制"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg></button>
    `;
    actions.querySelector('.act-copy-user').addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(text); toast('已复制', 'success'); } catch {}
    });
    actions.querySelector('.act-rewind').addEventListener('click', () => rollbackToTurn(turnIdx));
    row.appendChild(actions);

    $('chatContainer').appendChild(row);
    maybeScrollToBottom(true);
    return row;
  }

  async function rollbackToTurn(turnIdx) {
    if (state.busy) { toast('请先停止当前运行再回退', 'error'); return; }
    try {
      const data = await apiJSON('/api/sessions/rollback', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ turn_index: turnIdx }),
      });
      renderHistoryMessages(data.messages || []);
      updateContextPill(data.context_tokens || 0);
      $('inputBox').value = data.content || '';
      autoResizeInput();
      $('inputBox').focus();
      toast('已回退到该节点，可修改后重发', 'success');
    } catch (e) { toast('回退失败: ' + e.message, 'error'); }
  }

  function renderHistoryMessages(msgs) {
    clearChatMessages();
    msgs.forEach((m) => {
      if (m.role === 'user') appendUserMessage(m.content || '', m.attachments || [], m.turn_index);
      else if (m.role === 'assistant' && (m.content || m.reasoning)) {
        const turn = createAssistantTurn();
        if (m.reasoning) turn.setStaticReasoning(m.reasoning);
        turn.setStaticText(m.content || '');
      }
    });
  }

  // 过程时间线：思考 / 工具调用 / 模型重试 统一收进「已完成 · 用时」折叠块
  const PROC_ICONS = {
    terminal: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M4 17l6-5-6-5"/><path d="M12 19h8"/></svg>',
    search: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><circle cx="11" cy="11" r="7"/><path d="m21 21-4.3-4.3"/></svg>',
    file: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6"/></svg>',
    edit: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M12 20h9"/><path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4z"/></svg>',
    folder: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>',
    globe: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M3 12h18"/><path d="M12 3a14 14 0 0 1 0 18a14 14 0 0 1 0-18z"/></svg>',
    wrench: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M14.7 6.3a1 1 0 0 0 0 1.4l1.6 1.6a1 1 0 0 0 1.4 0l3.77-3.77a6 6 0 0 1-7.94 7.94l-6.91 6.91a2.12 2.12 0 0 1-3-3l6.91-6.91a6 6 0 0 1 7.94-7.94l-3.76 3.76z"/></svg>',
    bulb: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M9 18h6"/><path d="M10 22h4"/><path d="M12 2a7 7 0 0 0-4 12.7V16h8v-1.3A7 7 0 0 0 12 2z"/></svg>',
    retry: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 1 1-2.64-6.36"/><path d="M21 3v6h-6"/></svg>',
    check: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M20 6 9 17l-5-5"/></svg>',
    alert: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M12 9v4"/><path d="M12 17h.01"/><path d="M10.3 3.9 1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0z"/></svg>',
    stop: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><rect x="6" y="6" width="12" height="12" rx="2"/></svg>',
  };

  const TOOL_META = {
    read_file: { label: 'Read', icon: 'file', compact: true },
    list_dir: { label: 'List', icon: 'folder', compact: true },
    file_info: { label: 'Stat', icon: 'file', compact: true },
    find_files: { label: 'Find', icon: 'search', compact: true },
    grep_search: { label: 'Grep', icon: 'search', compact: true },
    search_knowledge: { label: 'Knowledge', icon: 'search', compact: true },
    search_tools: { label: 'Tools', icon: 'wrench', compact: true },
    mkdir: { label: 'Mkdir', icon: 'folder', compact: true },
    move_file: { label: 'Move', icon: 'edit', compact: true },
    copy_file: { label: 'Copy', icon: 'edit', compact: true },
    delete_file: { label: 'Delete', icon: 'edit', compact: true },
    Time: { label: 'Time', icon: 'wrench', compact: true },
    clipboard: { label: 'Clipboard', icon: 'file', compact: true },
    open_target: { label: 'Open', icon: 'globe', compact: true },
    edit_file: { label: 'Edit', icon: 'edit' },
    write_file: { label: 'Write', icon: 'edit' },
    multi_edit: { label: 'MultiEdit', icon: 'edit' },
    run_command: { label: 'Run', icon: 'terminal' },
    git_inspect: { label: 'Git', icon: 'terminal' },
    http_get: { label: 'GET', icon: 'globe' },
    http_request: { label: 'HTTP', icon: 'globe' },
    search: { label: 'Search', icon: 'search' },
    sys_inspect: { label: 'System', icon: 'terminal' },
    ask_user_question: { label: 'Ask', icon: 'bulb' },
    exit_plan_mode: { label: 'Plan', icon: 'file' },
  };

  function toolMeta(name) {
    return TOOL_META[name] || { label: name, icon: 'wrench' };
  }

  function fmtClock(ms) {
    const total = Math.max(0, Math.round(ms / 1000));
    if (total < 1) return '不足 1 秒';
    const m = Math.floor(total / 60), s = total % 60;
    return m > 0 ? `${m} 分 ${s} 秒` : `${s} 秒`;
  }

  function fmtStepDur(ms) {
    const v = Math.max(1, Math.round(ms));
    if (v < 1000) return `${v}ms`;
    if (v < 60000) return `${(v / 1000).toFixed(1).replace(/\.0$/, '')}s`;
    return fmtClock(v);
  }

  const CHEVRON_SVG = '<svg class="step-chevron" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="9 18 15 12 9 6"/></svg>';

  function createAssistantTurn(promptForRetry = '') {
    hideWelcome();
    const row = document.createElement('div');
    row.className = 'msg-row assistant';

    // 过程折叠块：执行中显示「执行中 · 已用时 x」，结束后折叠为「已完成 · 用时 x」，点击展开过程明细
    const proc = document.createElement('div');
    proc.className = 'proc-box';
    proc.hidden = true;
    proc.innerHTML = `
      <div class="proc-head">
        <span class="proc-ind"></span>
        <span class="proc-title">执行中…</span>
        ${CHEVRON_SVG}
      </div>
      <div class="proc-body"></div>
    `;
    proc.querySelector('.proc-head').addEventListener('click', () => proc.classList.toggle('open'));
    row.appendChild(proc);

    const procInd = proc.querySelector('.proc-ind');
    const procTitle = proc.querySelector('.proc-title');
    const procBody = proc.querySelector('.proc-body');

    const bubble = document.createElement('div');
    bubble.className = 'msg-bubble md';
    bubble.hidden = true;
    row.appendChild(bubble);

    const actions = document.createElement('div');
    actions.className = 'msg-actions';
    actions.hidden = true;
    actions.innerHTML = `
      <button class="msg-act-btn act-copy" type="button" title="复制"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg></button>
      ${promptForRetry ? '<button class="msg-act-btn act-retry" type="button" title="重新生成"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 2v6h-6"/><path d="M3 12a9 9 0 0 1 15-6.7L21 8"/><path d="M3 22v-6h6"/><path d="M21 12a9 9 0 0 1-15 6.7L3 16"/></svg></button>' : ''}
    `;
    row.appendChild(actions);

    $('chatContainer').appendChild(row);
    maybeScrollToBottom();

    const stepMap = new Map();
    const fileGroupMap = new Map();
    let lastGroup = null;
    let rawText = '', reasoningText = '', hasError = false, abortedByUser = false;
    let procState = 'running', ended = false, finalMs = 0, stepSeq = 0, retryCount = 0, thinkItem = null;
    const turnStart = performance.now();
    const elapsed = () => (ended ? finalMs : Math.max(0, Math.round(performance.now() - turnStart)));

    const renderProcHead = () => {
      if (proc.hidden) return;
      const ms = elapsed();
      if (procState === 'running') {
        procInd.innerHTML = '<span class="spinner"></span>';
        procTitle.textContent = `执行中 · 已用时 ${fmtClock(ms)}`;
        return;
      }
      if (procState === 'history') {
        proc.dataset.state = 'done';
        procInd.innerHTML = PROC_ICONS.bulb;
        procTitle.textContent = `思考过程 · ${reasoningText.length} 字`;
        return;
      }
      const cfg = {
        done: { cls: 'done', icon: PROC_ICONS.check, text: '已完成' },
        error: { cls: 'error', icon: PROC_ICONS.alert, text: '执行失败' },
        aborted: { cls: 'aborted', icon: PROC_ICONS.stop, text: '已中断' },
      }[procState] || { cls: 'done', icon: PROC_ICONS.check, text: '已完成' };
      proc.dataset.state = cfg.cls;
      procInd.innerHTML = cfg.icon;
      procTitle.textContent = `${cfg.text} · 用时 ${fmtClock(ms)}`;
    };

    const showProc = () => {
      if (!proc.hidden) return;
      proc.hidden = false;
      proc.classList.add('open');
      renderProcHead();
    };

    const tickTimer = setInterval(() => { if (procState === 'running') renderProcHead(); }, 1000);

    const finalize = (kind) => {
      if (ended) return;
      finishThinking();
      ended = true;
      finalMs = Math.max(0, Math.round(performance.now() - turnStart));
      procState = kind;
      clearInterval(tickTimer);
      if (!proc.hidden) {
        proc.classList.remove('open');
        renderProcHead();
      }
    };

    const finishThinking = () => {
      if (!thinkItem || thinkItem.dataset.done === '1') return;
      thinkItem.dataset.done = '1';
      thinkItem.classList.remove('open');
      thinkItem.querySelector('.proc-icon').innerHTML = PROC_ICONS.bulb;
      thinkItem.querySelector('.proc-label').textContent = `已思考 (${reasoningText.length} 字)`;
      if (procState === 'running') renderProcHead();
    };

    const streamer = createSmoothStreamer(
      (displayed, isStreaming) => {
        if (hasError) return;
        rawText = displayed;
        if (displayed) {
          finishThinking();
          bubble.hidden = false;
          bubble.classList.toggle('streaming-cursor', !!isStreaming);
          bubble.innerHTML = renderMarkdown(displayed, isStreaming);
        }
        maybeScrollToBottom();
      },
      () => {
        if (hasError) return;
        finishThinking();
        bubble.classList.remove('streaming-cursor');
        if (!rawText && !reasoningText && stepMap.size === 0 && retryCount === 0) { clearInterval(tickTimer); row.remove(); return; }
        if (rawText) {
          bubble.hidden = false;
          actions.hidden = false;
        }
        finalize(abortedByUser ? 'aborted' : 'done');
      }
    );

    actions.querySelector('.act-copy').addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(rawText); toast('已复制', 'success'); } catch {}
    });
    const retryBtn = actions.querySelector('.act-retry');
    if (retryBtn) retryBtn.addEventListener('click', () => { if (!state.busy && promptForRetry) sendMessage(promptForRetry); });

    return {
      pushReasoning(chunk) {
        if (!chunk || ended) return;
        reasoningText += chunk;
        if (!thinkItem) {
          lastGroup = null;
          thinkItem = document.createElement('div');
          thinkItem.className = 'proc-item proc-think open';
          thinkItem.innerHTML = `
            <div class="proc-item-head">
              <span class="proc-icon"><span class="spinner"></span></span>
              <span class="proc-label">思考中…</span>
              ${CHEVRON_SVG}
            </div>
            <div class="proc-detail proc-think-body"></div>
          `;
          thinkItem.querySelector('.proc-item-head').addEventListener('click', (e) => { e.stopPropagation(); thinkItem.classList.toggle('open'); });
          procBody.appendChild(thinkItem);
        }
        const thinkBody = thinkItem.querySelector('.proc-think-body');
        const atBottom = thinkBody.scrollHeight - thinkBody.scrollTop - thinkBody.clientHeight < 28;
        thinkBody.textContent = reasoningText;
        if (atBottom) thinkBody.scrollTop = thinkBody.scrollHeight;
        showProc();
        maybeScrollToBottom();
      },
      setStaticReasoning(full) {
        if (!full) return;
        reasoningText = full;
        ended = true;
        clearInterval(tickTimer);
        procState = 'history';
        thinkItem = document.createElement('div');
        thinkItem.className = 'proc-item proc-think open';
        thinkItem.dataset.done = '1';
        thinkItem.innerHTML = `
          <div class="proc-item-head">
            <span class="proc-icon">${PROC_ICONS.bulb}</span>
            <span class="proc-label">已思考 (${full.length} 字)</span>
            ${CHEVRON_SVG}
          </div>
          <div class="proc-detail proc-think-body"></div>
        `;
        thinkItem.querySelector('.proc-think-body').textContent = full;
        thinkItem.querySelector('.proc-item-head').addEventListener('click', (e) => { e.stopPropagation(); thinkItem.classList.toggle('open'); });
        procBody.appendChild(thinkItem);
        proc.hidden = false;
        proc.classList.remove('open');
        renderProcHead();
      },
      pushChunk(chunk) { streamer.push(chunk); },
      setStaticText(full) {
        ended = true;
        clearInterval(tickTimer);
        rawText = full || '';
        bubble.hidden = false;
        bubble.classList.remove('streaming-cursor');
        bubble.innerHTML = renderMarkdown(rawText, false);
        if (rawText) actions.hidden = false;
        maybeScrollToBottom();
      },
      setError(msg) {
        if (hasError) return;
        hasError = true;
        streamer.abort();
        finalize('error');
        row.className = 'msg-row error';
        bubble.hidden = false;
        bubble.classList.remove('md', 'streaming-cursor');
        bubble.textContent = msg;
        actions.hidden = true;
        maybeScrollToBottom(true);
      },
      finish(immediate = false) { if (immediate) streamer.flush(); else streamer.end(); },
      abort() { abortedByUser = true; streamer.abort(); },
      upsertTool(evt) {
        if (ended) return;
        finishThinking();
        const name = evt.name || 'tool';
        const key = evt.id || '';
        const meta = toolMeta(name);
        let call = key ? stepMap.get(key) : null;
        if (!call && !key) {
          for (const cand of stepMap.values()) {
            if (cand.name === name && (cand.phase === 'start' || cand.phase === 'confirm')) { call = cand; break; }
          }
        }
        if (!call) {
          const uid = key || `${name}#${++stepSeq}`;
          call = { uid, name, meta, phase: 'start', startedAt: performance.now(), durationMs: null, args: '', detail: '', brief: '', fileTarget: null, group: null };
          stepMap.set(uid, call);
        }

        call.phase = evt.phase || 'start';
        if (evt.arguments) call.args = evt.arguments;
        if (evt.detail != null && evt.detail !== '') call.detail = String(evt.detail);
        if (call.phase !== 'start' && call.phase !== 'confirm' && call.durationMs == null) {
          call.durationMs = Math.max(1, Math.round(performance.now() - call.startedAt));
        }

        const ft = extractToolFileTarget(name, call.args);
        if (ft) call.fileTarget = ft;
        const brief = toolBrief(call.args, name);
        if (brief) call.brief = brief;

        let group = call.group;
        if (!group) {
          const fileKey = (name === 'read_file' || name === 'file_info') && call.fileTarget?.path ? `${name}::${call.fileTarget.path}` : '';
          if (fileKey && fileGroupMap.has(fileKey)) {
            group = fileGroupMap.get(fileKey);
            lastGroup = null;
          } else if (!fileKey && meta.compact && name !== 'read_file' && name !== 'file_info' && lastGroup && lastGroup.name === name) {
            group = lastGroup;
          } else {
            const item = document.createElement('div');
            item.className = 'proc-item proc-tool';
            item.innerHTML = `
              <div class="proc-item-head">
                <span class="proc-icon">${PROC_ICONS[meta.icon] || PROC_ICONS.wrench}</span>
                <span class="proc-label"></span>
                <span class="proc-count"></span>
                <span class="proc-brief"></span>
                <span class="proc-dur"></span>
                ${CHEVRON_SVG}
              </div>
              <div class="proc-detail"></div>
            `;
            item.querySelector('.proc-label').textContent = meta.label;
            procBody.appendChild(item);
            group = { item, name, meta, calls: [], filePath: call.fileTarget?.path || '', startLine: null, endLine: null };
            item.querySelector('.proc-item-head').addEventListener('click', (e) => {
              e.stopPropagation();
              if (group.item.classList.contains('is-file-link') && group.filePath) {
                previewFile(group.filePath, { startLine: group.startLine, endLine: group.endLine });
                return;
              }
              if (group.item.classList.contains('no-expand')) return;
              group.item.classList.toggle('open');
            });
            if (fileKey) {
              fileGroupMap.set(fileKey, group);
              lastGroup = null;
            } else if (meta.compact && name !== 'read_file' && name !== 'file_info') {
              lastGroup = group;
            } else {
              lastGroup = null;
            }
          }
          call.group = group;
          group.calls.push(call);
        }

        if (call.fileTarget?.path) {
          group.filePath = call.fileTarget.path;
          group.startLine = call.fileTarget.startLine || null;
          group.endLine = call.fileTarget.endLine || null;
        }

        renderToolGroup(group);
        showProc();
        renderProcHead();
        maybeScrollToBottom();
      },
      pushRetry(evt) {
        if (ended || !evt) return;
        finishThinking();
        lastGroup = null;
        retryCount++;
        // 兼容两种负载：failover（切模型：from_model/to_model）与 retry（同模型重试：attempt/max_attempts/delay_ms/elapsed_ms）
        const isFailover = !!(evt.from_model || evt.to_model);
        const rawReason = String(evt.reason || '');
        const reason = rawReason.split('\n')[0].trim();
        let label = '已重试模型请求', dur = '';
        const rows = [];
        if (isFailover) {
          const from = evt.from_model || '', to = evt.to_model || '';
          if (from || to) rows.push(`<div class="proc-sub">切换模型: <code>${escapeHtml(from || '?')}</code> → <code>${escapeHtml(to || '?')}</code></div>`);
        } else {
          const attempt = Number(evt.attempt) || 0, max = Number(evt.max_attempts) || 0;
          if (attempt > 0) label = max > 0 ? `已重试模型请求 (${attempt}/${max})` : `已重试模型请求 (${attempt})`;
          const elapsed = Number(evt.elapsed_ms) || 0;
          if (elapsed > 0) dur = fmtStepDur(elapsed);
          const delay = Number(evt.delay_ms) || 0;
          if (delay > 0) rows.push(`<div class="proc-sub">重试延迟: ${fmtStepDur(delay)}</div>`);
        }
        if (reason) rows.push(`<div class="proc-sub">失败原因: <span title="${escapeHtml(rawReason)}">${escapeHtml(reason.length > 180 ? reason.slice(0, 180) + '…' : reason)}</span></div>`);
        const item = document.createElement('div');
        item.className = 'proc-item proc-retry';
        item.innerHTML = `
          <div class="proc-item-head">
            <span class="proc-icon">${PROC_ICONS.retry}</span>
            <span class="proc-label"></span>
            ${dur ? '<span class="proc-dur"></span>' : ''}
          </div>
          ${rows.join('')}
        `;
        item.querySelector('.proc-label').textContent = label;
        const durEl = item.querySelector('.proc-dur');
        if (durEl) durEl.textContent = dur;
        procBody.appendChild(item);
        showProc();
        renderProcHead();
        maybeScrollToBottom();
      },
    };
  }

  function formatMaybeJSON(s) { try { return JSON.stringify(JSON.parse(s), null, 2); } catch { return s; } }

  function extractToolFileTarget(name, args) {
    if (name !== 'read_file' && name !== 'file_info') return null;
    if (!args) return null;
    let obj;
    try { obj = JSON.parse(args); } catch { return null; }
    if (!obj || typeof obj !== 'object' || Array.isArray(obj)) return null;
    const rawPath = typeof obj.path === 'string' ? obj.path : (typeof obj.file_path === 'string' ? obj.file_path : '');
    const p = rawPath.trim().replace(/\\/g, '/');
    if (!p) return null;
    const startLine = Number(obj.start_line) > 0 ? Math.floor(Number(obj.start_line)) : null;
    const endLine = Number(obj.end_line) > 0 ? Math.floor(Number(obj.end_line)) : null;
    return { path: p, startLine, endLine };
  }

  function renderToolGroup(group) {
    const calls = group.calls;
    const countEl = group.item.querySelector('.proc-count');
    if (countEl) countEl.textContent = calls.length > 1 ? `×${calls.length}` : '';

    let groupPhase = 'done';
    if (calls.some((c) => c.phase === 'confirm')) groupPhase = 'confirm';
    else if (calls.some((c) => c.phase === 'start')) groupPhase = 'start';
    else if (calls.some((c) => c.phase === 'error')) groupPhase = 'error';
    else if (calls.some((c) => c.phase === 'denied')) groupPhase = 'denied';

    const durEl = group.item.querySelector('.proc-dur');
    group.item.classList.remove('error', 'denied');
    if (groupPhase === 'start') durEl.textContent = '执行中';
    else if (groupPhase === 'confirm') durEl.textContent = '待审批';
    else if (groupPhase === 'denied') { group.item.classList.add('denied'); durEl.textContent = '已拒绝'; }
    else if (groupPhase === 'error') { group.item.classList.add('error'); durEl.textContent = '失败'; }
    else {
      const totalMs = calls.reduce((acc, c) => acc + (c.durationMs != null ? c.durationMs : 0), 0);
      durEl.textContent = fmtStepDur(totalMs);
    }

    const briefEl = group.item.querySelector('.proc-brief');
    if (briefEl) {
      let briefText = '';
      if (group.name === 'read_file' || group.name === 'file_info') {
        if (calls.length > 1 && group.filePath) {
          briefText = group.filePath.length > 48 ? group.filePath.slice(0, 48) + '…' : group.filePath;
        } else {
          for (let i = calls.length - 1; i >= 0; i--) {
            if (calls[i].brief) { briefText = calls[i].brief; break; }
          }
          if (!briefText && group.filePath) briefText = group.filePath.slice(0, 48);
        }
      } else {
        for (let i = calls.length - 1; i >= 0; i--) {
          if (calls[i].brief) { briefText = calls[i].brief; break; }
        }
      }
      briefEl.textContent = briefText;
    }

    const isFilePreview = (group.name === 'read_file' || group.name === 'file_info')
      && !!group.filePath
      && groupPhase !== 'error'
      && groupPhase !== 'denied';

    const headEl = group.item.querySelector('.proc-item-head');
    const bodyEl = group.item.querySelector('.proc-detail');
    bodyEl.innerHTML = '';

    if (isFilePreview) {
      group.item.classList.add('is-file-link');
      group.item.classList.remove('no-expand', 'open');
      if (headEl) headEl.title = '点击在右侧抽屉查看代码';
      return;
    }

    group.item.classList.remove('is-file-link');
    if (headEl) headEl.removeAttribute('title');

    const canExpand = !group.meta.compact || groupPhase === 'error' || groupPhase === 'denied';
    group.item.classList.toggle('no-expand', !canExpand);
    if (!canExpand) {
      group.item.classList.remove('open');
      return;
    }

    const focusCall = calls.find((c) => c.phase === 'error' || c.phase === 'denied') || calls[calls.length - 1];
    if (!focusCall) return;
    if (focusCall.args) {
      const argLine = document.createElement('div');
      argLine.textContent = '参数: ' + compactArgs(focusCall.args);
      bodyEl.appendChild(argLine);
    }
    if (focusCall.detail) {
      const detail = String(focusCall.detail);
      if (detail.includes('```diff\n')) {
        const m = detail.match(/```diff\n([\s\S]*?)```/);
        if (m) {
          const header = document.createElement('div');
          header.textContent = '输出: ' + summarizeOutput(detail.split('```diff')[0], 2, 160).replace(/\n/g, ' ');
          bodyEl.appendChild(header);
          const diffLines = m[1].replace(/\s+$/, '').split('\n');
          const diffBox = document.createElement('div');
          diffBox.innerHTML = renderDiffHtml(diffLines.slice(0, 12).join('\n'))
            + (diffLines.length > 12 ? `<div class="proc-sub">… 已省略 ${diffLines.length - 12} 行 Diff</div>` : '');
          bodyEl.appendChild(diffBox);
        } else {
          bodyEl.appendChild(document.createTextNode('输出:\n' + summarizeOutput(detail)));
        }
      } else {
        bodyEl.appendChild(document.createTextNode('输出:\n' + summarizeOutput(detail)));
      }
    }
  }

  // 过程卡片只给摘要：折叠时靠一句话说明「对谁做了什么」，展开后也不铺开整段参数/输出原文。
  function toolBrief(args, name) {
    if (!args) return '';
    let obj;
    try { obj = JSON.parse(args); } catch { return ''; }
    if (!obj || typeof obj !== 'object' || Array.isArray(obj)) return '';
    if ((name === 'move_file' || name === 'copy_file') && typeof obj.source === 'string' && typeof obj.destination === 'string') {
      const s = `${obj.source.trim()} → ${obj.destination.trim()}`;
      return s.length > 48 ? s.slice(0, 48) + '…' : s;
    }
    if (name === 'multi_edit' && Array.isArray(obj.files) && obj.files.length > 0) {
      if (obj.files.length === 1 && typeof obj.files[0]?.path === 'string') {
        return obj.files[0].path.trim().slice(0, 48);
      }
      return `${obj.files.length} files`;
    }
    if (name === 'read_file' && typeof obj.path === 'string' && obj.path.trim()) {
      const p = obj.path.trim();
      if (obj.start_line || obj.end_line) {
        const range = `${obj.start_line || 1}-${obj.end_line || ''}`;
        const s = `${p}:${range}`;
        return s.length > 48 ? s.slice(0, 48) : s;
      }
      return p.slice(0, 48);
    }
    const keys = ['path', 'file', 'file_path', 'command', 'cmd', 'url', 'query', 'pattern', 'dir', 'model', 'name', 'target'];
    for (const k of keys) {
      const v = obj[k];
      if (typeof v === 'string' && v.trim()) return v.trim().replace(/\s+/g, ' ').slice(0, 48);
    }
    return '';
  }

  // 参数压成一行 key=value，最多 3 项，单值截断，避免展开后满屏 JSON。
  function compactArgs(s) {
    let obj;
    try { obj = JSON.parse(s); } catch { return String(s).replace(/\s+/g, ' ').slice(0, 120); }
    if (!obj || typeof obj !== 'object' || Array.isArray(obj)) return String(s).replace(/\s+/g, ' ').slice(0, 120);
    const pairs = Object.entries(obj).map(([k, v]) => {
      const raw = (v !== null && typeof v === 'object') ? JSON.stringify(v) : String(v);
      return `${k}=${raw.length > 60 ? raw.slice(0, 60) + '…' : raw}`;
    });
    const shown = pairs.slice(0, 3).join(' · ');
    return pairs.length > 3 ? `${shown} · …(共 ${pairs.length} 项)` : shown;
  }

  // 输出只留前若干行/字符，其余折叠为一行省略提示。
  function summarizeOutput(text, maxLines = 6, maxChars = 600) {
    const lines = String(text == null ? '' : text).replace(/\s+$/, '').split('\n');
    let clipped = lines.slice(0, maxLines).join('\n');
    if (clipped.length > maxChars) clipped = clipped.slice(0, maxChars) + '…';
    const omitted = lines.length - maxLines;
    return clipped + (omitted > 0 ? `\n… 已省略 ${omitted} 行` : '');
  }

  $('chatContainer').addEventListener('click', async (e) => {
    const btn = e.target.closest('.code-copy');
    if (!btn) return;
    const code = btn.closest('pre')?.querySelector('code');
    if (!code) return;
    try {
      await navigator.clipboard.writeText(code.textContent || '');
      btn.classList.add('copied');
      btn.title = '已复制';
      setTimeout(() => { btn.classList.remove('copied'); btn.title = '复制代码'; }, 1400);
    } catch {}
  });

  // Live Task Checklist
  function renderLiveSteps(steps) {
    const bar = $('liveStepsBar');
    if (!steps || steps.length === 0) { bar.hidden = true; return; }
    bar.hidden = false;
    const doneCnt = steps.filter((s) => s.status === 'done').length;
    $('liveStepsTitle').textContent = `任务进度 (${doneCnt}/${steps.length})`;
    $('liveStepsList').innerHTML = steps.map((s) => {
      const icon = s.status === 'done' ? '✓' : s.status === 'in_progress' ? '●' : s.status === 'failed' ? '✕' : '○';
      return `<div class="live-step-row ${escapeHtml(s.status)}"><span>${icon}</span><span>${escapeHtml(s.title)}</span></div>`;
    }).join('');
  }
  $('liveStepsToggle').addEventListener('click', () => $('liveStepsBar').classList.toggle('open'));

  // Left Activity Bar & Explorer & Changes
  document.querySelectorAll('.act-btn[data-view]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const view = btn.getAttribute('data-view');
      document.querySelectorAll('.act-btn[data-view]').forEach((b) => b.classList.toggle('active', b === btn));
      document.querySelectorAll('.left-view').forEach((v) => v.classList.toggle('active', v.id === `view-${view}`));
      $('leftDock').classList.remove('collapsed');
      if (view === 'explorer') loadFileTree();
      if (view === 'changes') loadChanges();
    });
  });

  const toggleLeftDock = () => $('leftDock').classList.toggle('collapsed');
  $('btnToggleLeft').addEventListener('click', toggleLeftDock);
  $('btnDockToggle').addEventListener('click', toggleLeftDock);
  $('btnToggleRight').addEventListener('click', () => $('rightWorkbench').classList.toggle('collapsed'));
  $('btnCloseRight').addEventListener('click', () => $('rightWorkbench').classList.add('collapsed'));
  $('btnActTools').addEventListener('click', () => openWorkbenchTab('tools'));
  const sideModels = $('btnSideModels'); if (sideModels) sideModels.addEventListener('click', () => openWorkbenchTab('models'));
  const sidePerms = $('btnSidePerms'); if (sidePerms) sidePerms.addEventListener('click', () => openWorkbenchTab('permissions'));
  const sideSettings = $('btnSideSettings'); if (sideSettings) sideSettings.addEventListener('click', () => openWorkbenchTab('settings'));

  function openWorkbenchTab(tabName) {
    $('rightWorkbench').classList.remove('collapsed');
    document.querySelectorAll('.wb-tab').forEach((t) => t.classList.toggle('active', t.getAttribute('data-wb') === tabName));
    document.querySelectorAll('.wb-pane').forEach((p) => p.classList.toggle('active', p.id === `wb-${tabName}`));
    if (tabName === 'tools') loadTools();
    if (tabName === 'models') Models.load();
    if (tabName === 'permissions') renderPermissionsPane();
    if (tabName === 'metrics') refreshMetrics();
    if (tabName === 'config') { loadRagDir(); loadPrompt(); }
    if (tabName === 'extensions') Extensions.render();
    if (tabName === 'tasks') TaskCenter.render();
    if (tabName === 'settings') Settings.render();
  }
  document.querySelectorAll('.wb-tab').forEach((btn) => {
    btn.addEventListener('click', () => openWorkbenchTab(btn.getAttribute('data-wb')));
  });

  async function apiJSON(url, opts = {}) {
    const res = await fetch(url, opts);
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    return data;
  }

  // Explorer Tree
  async function loadFileTree() {
    try {
      const data = await apiJSON('/api/fs/tree?path=.&depth=2');
      const container = $('fileTree');
      container.innerHTML = '';
      renderTreeNodes(container, data.nodes || []);
    } catch {}
  }

  function renderTreeNodes(parentEl, nodes) {
    nodes.forEach((node) => {
      const row = document.createElement('div');
      row.className = 'tree-row';
      const icon = node.is_dir ? '▸' : '·';
      row.innerHTML = `<span style="width:12px;text-align:center;">${icon}</span><span class="tree-name">${escapeHtml(node.name)}</span><button class="tree-cite" type="button" title="插入 @${escapeHtml(node.path)}">@</button>`;
      row.querySelector('.tree-cite').addEventListener('click', (e) => {
        e.stopPropagation();
        insertAtInput(`@${node.path} `);
      });

      if (node.is_dir) {
        const childrenEl = document.createElement('div');
        childrenEl.className = 'tree-children';
        childrenEl.hidden = true;
        if (node.children && node.children.length) renderTreeNodes(childrenEl, node.children);
        row.addEventListener('click', async () => {
          childrenEl.hidden = !childrenEl.hidden;
          row.firstChild.textContent = childrenEl.hidden ? '▸' : '▾';
          if (!childrenEl.hidden && childrenEl.children.length === 0) {
            try {
              const sub = await apiJSON(`/api/fs/tree?path=${encodeURIComponent(node.path)}&depth=1`);
              renderTreeNodes(childrenEl, sub.nodes || []);
            } catch {}
          }
        });
        parentEl.appendChild(row);
        parentEl.appendChild(childrenEl);
      } else {
        row.addEventListener('click', () => previewFile(node.path));
        parentEl.appendChild(row);
      }
    });
  }
  $('btnRefreshTree').addEventListener('click', loadFileTree);

  async function previewFile(relPath, opts = {}) {
    try {
      const data = await apiJSON(`/api/fs/read?path=${encodeURIComponent(relPath)}`);
      state.currentPreviewPath = data.path;
      const startLine = Number(opts.startLine) > 0 ? Math.floor(Number(opts.startLine)) : null;
      const endLine = Number(opts.endLine) > 0 ? Math.floor(Number(opts.endLine)) : startLine;
      const rangeSuffix = startLine ? `:${startLine}${endLine && endLine !== startLine ? '-' + endLine : ''}` : '';
      $('previewPath').textContent = `${data.path}${rangeSuffix} (${data.lines} 行)`;
      $('btnCiteFile').hidden = false;
      const lines = (data.content || '').split('\n');
      const rows = lines.map((line, i) => {
        const ln = i + 1;
        const hl = startLine && ln >= startLine && ln <= (endLine || startLine) ? ' class="code-hl"' : '';
        return `<tr data-line="${ln}"${hl}><td class="code-ln">${ln}</td><td class="code-txt">${highlightCode(line, data.ext)}</td></tr>`;
      }).join('');
      $('previewContent').innerHTML = `<table class="code-table">${rows}</table>`;
      openWorkbenchTab('preview');
      if (startLine) {
        requestAnimationFrame(() => {
          const targetRow = $('previewContent').querySelector(`tr[data-line="${startLine}"]`);
          if (targetRow) targetRow.scrollIntoView({ block: 'center', behavior: 'smooth' });
        });
      }
    } catch (e) { toast('读取文件失败: ' + e.message, 'error'); }
  }

  $('btnCiteFile').addEventListener('click', () => {
    if (state.currentPreviewPath) insertAtInput(`@${state.currentPreviewPath} `);
  });

  async function loadChanges() {
    try {
      const data = await apiJSON('/api/fs/diff');
      const files = data.files || [];
      const badge = $('changesBadge');
      if (files.length > 0) { badge.hidden = false; badge.textContent = String(files.length); }
      else { badge.hidden = true; }

      const list = $('changesList');
      if (!data.is_git) { list.innerHTML = '<div class="preview-empty">当前目录不是 Git 仓库</div>'; return; }
      if (files.length === 0) { list.innerHTML = '<div class="preview-empty">工作区无未提交变更</div>'; return; }

      list.innerHTML = files.map((f) => {
        const cls = f.status.includes('?') || f.status.includes('A') ? 'add' : f.status.includes('D') ? 'del' : '';
        return `<div class="change-row" data-path="${escapeHtml(f.path)}"><span class="change-st ${cls}">${escapeHtml(f.status)}</span><span class="tree-name">${escapeHtml(f.path)}</span></div>`;
      }).join('');
      list.querySelectorAll('.change-row').forEach((r) => {
        r.addEventListener('click', () => {
          state.currentPreviewPath = r.dataset.path;
          $('previewPath').textContent = `Git Diff · ${r.dataset.path}`;
          $('btnCiteFile').hidden = false;
          $('previewContent').innerHTML = data.diff ? renderDiffHtml(data.diff) : '<div class="preview-empty">暂无可显示的 Diff（可能是新文件）</div>';
          openWorkbenchTab('preview');
        });
      });
    } catch {}
  }
  $('btnRefreshDiff').addEventListener('click', loadChanges);

  async function loadWorkspaceFiles() {
    try {
      const data = await apiJSON('/api/fs/files');
      state.workspaceFiles = data.files || [];
    } catch {}
  }

  function insertAtInput(text) {
    const el = $('inputBox');
    const pos = el.selectionStart || el.value.length;
    el.value = el.value.slice(0, pos) + text + el.value.slice(pos);
    el.focus();
    autoResizeInput();
  }

  // @ File & / Slash Autocomplete
  function updateAutocomplete() {
    const el = $('inputBox');
    const val = el.value;
    const caret = el.selectionStart || 0;
    const before = val.slice(0, caret);

    // 1. Slash command at start
    if (before.startsWith('/') && !before.includes(' ') && !before.includes('\n')) {
      const q = before.slice(1).toLowerCase();
      const hits = SLASH_COMMANDS.filter((c) => c.name.slice(1).includes(q));
      if (hits.length > 0) {
        state.mentionMode = 'slash';
        state.mentionStartIdx = 0;
        state.mentionItems = hits;
        state.mentionActiveIdx = 0;
        renderMentionPopover();
        return;
      }
    }

    // 2. @file mention
    const atMatch = before.match(/(^|\s)@([^\s@]*)$/);
    if (atMatch) {
      const q = atMatch[2].toLowerCase();
      const hits = state.workspaceFiles
        .filter((f) => f.toLowerCase().includes(q))
        .slice(0, 15)
        .map((f) => ({ name: f, desc: '引用工作区文件' }));
      if (hits.length > 0) {
        state.mentionMode = 'file';
        state.mentionStartIdx = before.length - atMatch[2].length - 1;
        state.mentionItems = hits;
        state.mentionActiveIdx = 0;
        renderMentionPopover();
        return;
      }
    }
    hideMentionPopover();
  }

  function renderMentionPopover() {
    const pop = $('mentionPopover');
    pop.hidden = false;
    pop.innerHTML = state.mentionItems.map((it, idx) =>
      `<div class="mention-item ${idx === state.mentionActiveIdx ? 'active' : ''}" data-idx="${idx}"><span class="mention-name">${escapeHtml(it.name)}</span><span class="mention-desc">${escapeHtml(it.desc || '')}</span></div>`
    ).join('');
    pop.querySelectorAll('.mention-item').forEach((row) => {
      row.addEventListener('mousedown', (e) => {
        e.preventDefault();
        applyMentionItem(Number(row.dataset.idx));
      });
    });
  }

  function hideMentionPopover() {
    state.mentionMode = null;
    $('mentionPopover').hidden = true;
  }

  function applyMentionItem(idx) {
    const item = state.mentionItems[idx];
    if (!item) return;
    if (state.mentionMode === 'slash') {
      $('inputBox').value = '';
      autoResizeInput();
      hideMentionPopover();
      if (item.action) item.action();
      else if (item.prompt) sendMessage(item.prompt);
      return;
    }
    if (state.mentionMode === 'file') {
      const el = $('inputBox');
      const caret = el.selectionStart || el.value.length;
      const prefix = el.value.slice(0, state.mentionStartIdx);
      const suffix = el.value.slice(caret);
      const inserted = `@${item.name} `;
      el.value = prefix + inserted + suffix;
      const newPos = prefix.length + inserted.length;
      el.setSelectionRange(newPos, newPos);
      autoResizeInput();
      hideMentionPopover();
    }
  }

  // Meta, Permissions, Models, Tools, Metrics, RAG, Prompt, Sessions
  function openModal(id) { $(id).hidden = false; }
  function closeModal(id) { $(id).hidden = true; }
  document.querySelectorAll('[data-close]').forEach((btn) => btn.addEventListener('click', () => closeModal(btn.getAttribute('data-close'))));

  function updateContextPill(tokens, maxTokens = 24000) {
    const pct = Math.min(100, Math.round((tokens / Math.max(1, maxTokens)) * 100));
    $('ctxFill').style.width = `${pct}%`;
    const fmt = (n) => (n >= 1000 ? `${(n / 1000).toFixed(1)}k` : String(n));
    $('ctxText').textContent = `${fmt(tokens)} / ${fmt(maxTokens)}`;
  }

  const PERM_META = {
    readonly: { label: '只读模式', icon: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M1 12s4-8 11-8 11 8 11 8-4 8-11 8-11-8-11-8z"/><circle cx="12" cy="12" r="3"/></svg>' },
    ask: { label: '审批模式', icon: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/><polyline points="9 12 11 14 15 10"/></svg>' },
    fast: { label: '快速模式', icon: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/><polygon points="12.8 8.5 9.6 13.2 12 13.2 11.2 17.2 14.4 12.2 12 12.2 12.8 8.5"/></svg>' },
    auto: { label: '自动模式', icon: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><polygon points="13 2 3 14 12 14 11 22 21 10 12 10 13 2"/></svg>' },
  };

  const RISK_TIER_META = {
    L0_SAFE: { label: '安全操作', cls: 'tier-safe' },
    L1_ELEVATED: { label: '可控风险', cls: 'tier-l1' },
    L2_CRITICAL: { label: '极高危操作', cls: 'tier-l2' },
    L3_FORBIDDEN: { label: '禁止操作', cls: 'tier-l3' },
  };

  function renderPermissionUI() {
    document.querySelectorAll('.perm-item').forEach((b) => b.classList.toggle('active', b.getAttribute('data-perm') === state.permissionMode));
    document.querySelectorAll('#drawerPermCards .perm-card').forEach((c) => c.classList.toggle('active', c.getAttribute('data-perm') === state.permissionMode));
    const names = { readonly: '只读', ask: '审批', fast: '快速', auto: '自动' };
    $('sbPerm').textContent = `权限: ${names[state.permissionMode] || state.permissionMode}`;
    const meta = PERM_META[state.permissionMode] || PERM_META.ask;
    const picker = $('permSwitch');
    if (picker) picker.dataset.mode = state.permissionMode;
    if ($('permTriggerIcon')) $('permTriggerIcon').innerHTML = meta.icon;
    if ($('permTriggerLabel')) $('permTriggerLabel').textContent = meta.label;
    const badge = $('fastGrantBadge');
    if (badge) {
      badge.textContent = state.fastL1Granted ? '已放行' : '未放行';
      badge.classList.toggle('ok', !!state.fastL1Granted);
    }
    const grantBtn = $('btnGrantFast');
    if (grantBtn) {
      grantBtn.disabled = !!state.fastL1Granted;
      grantBtn.textContent = state.fastL1Granted ? '本会话已放行全部非高危' : '一键放行全部非高危';
    }
    const grantText = $('fastGrantText');
    if (grantText) {
      grantText.textContent = state.fastL1Granted
        ? '本会话全部 L1 非高危操作已自动放行；极高危 L2 仍强制逐次审批，禁止类 L3 继续拦截。'
        : '放行本会话全部 L1 非高危操作，无需逐次确认；极高危 L2 仍强制逐次审批，禁止类 L3 继续拦截。';
    }
  }

  function renderPermissionsPane() {
    renderPermissionUI();
    const label = (n) => (n === '*:L1_ELEVATED' ? '全部非高危操作 (L1)' : n);
    $('allowlistBox').innerHTML = state.sessionAllowed.length
      ? state.sessionAllowed.map((n) => `<span class="tag-chip">${escapeHtml(label(n))}</span>`).join('')
      : '<span class="pane-sub">暂无免审批工具</span>';
    $('riskyToolsBox').innerHTML = state.riskyTools.map((n) => `<span class="tag-chip">${escapeHtml(n)}</span>`).join('');
  }

  async function setPermissionMode(mode) {
    try {
      const res = await apiJSON('/api/permissions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ mode }) });
      state.permissionMode = res.mode;
      state.sessionAllowed = res.session_allowed || [];
      if (typeof res.fast_l1_granted === 'boolean') state.fastL1Granted = res.fast_l1_granted;
      renderPermissionsPane();
      toast(`权限模式已切换为：${mode}`, 'success');
    } catch (e) { toast('切换权限失败: ' + e.message, 'error'); }
  }
  document.querySelectorAll('.perm-item, #drawerPermCards .perm-card').forEach((btn) => {
    btn.addEventListener('click', () => { setPermissionMode(btn.getAttribute('data-perm')); $('permMenu').hidden = true; });
  });
  $('btnPermPicker').addEventListener('click', (e) => { e.stopPropagation(); $('permMenu').hidden = !$('permMenu').hidden; });
  $('permMenu').addEventListener('click', (e) => e.stopPropagation());
  document.addEventListener('click', () => { $('permMenu').hidden = true; });
  $('btnClearAllowlist').addEventListener('click', async () => {
    try {
      const res = await apiJSON('/api/permissions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ clear_session_allowed: true }) });
      state.sessionAllowed = res.session_allowed || [];
      if (typeof res.fast_l1_granted === 'boolean') state.fastL1Granted = res.fast_l1_granted;
      renderPermissionsPane();
      toast('已重置白名单', 'success');
    } catch {}
  });
  // 权限：一键放行全部非高危（会话级）
  async function grantFastL1() {
    try {
      const res = await apiJSON('/api/permissions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ grant_fast_l1: true }) });
      state.sessionAllowed = res.session_allowed || [];
      state.fastL1Granted = !!res.fast_l1_granted;
      renderPermissionUI();
      if ($('wb-permissions').classList.contains('active')) renderPermissionsPane();
      toast(state.fastL1Granted ? '已放行本会话全部非高危操作' : '当前核心未提供快速放行能力', state.fastL1Granted ? 'success' : 'info');
    } catch (e) { toast('放行失败: ' + e.message, 'error'); }
  }
  const grantFastBtn = $('btnGrantFast');
  if (grantFastBtn) grantFastBtn.addEventListener('click', () => grantFastL1());

  function renderModelList() {
    $('modelName').textContent = state.currentModel || '未配置模型';
    const list = $('modelList');
    list.innerHTML = '';
    state.models.forEach((m) => {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'model-opt' + (m === state.currentModel ? ' active' : '');
      btn.innerHTML = `<span>${escapeHtml(m)}</span>${m === state.currentModel ? '<span>✓</span>' : ''}`;
      btn.addEventListener('click', () => switchModel(m));
      list.appendChild(btn);
    });
  }

  async function switchModel(modelName) {
    const m = (modelName || '').trim();
    if (!m) return;
    try {
      const data = await apiJSON('/api/models', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ model: m }) });
      state.currentModel = data.current; state.models = data.models || [];
      renderModelList();
      if ($('sideModelName')) $('sideModelName').textContent = state.currentModel || '未配置';
      $('modelPopover').hidden = true;
      toast(`已切换模型：${data.current}`, 'success');
    } catch (e) { toast('切换模型失败: ' + e.message, 'error'); }
  }

  $('btnModelPicker').addEventListener('click', (e) => { e.stopPropagation(); $('modelPopover').hidden = !$('modelPopover').hidden; });
  $('modelPopover').addEventListener('click', (e) => e.stopPropagation());
  document.addEventListener('click', () => { $('modelPopover').hidden = true; });
  $('customModelInput').addEventListener('keydown', (e) => {
    if (e.key === 'Enter') { e.preventDefault(); switchModel($('customModelInput').value); $('customModelInput').value = ''; }
  });

  // 模型配置面板：查看端点、添加自定义模型（名称 / Base URL / API Key）、切换与移除
  const Models = {
    data: { current: '', models: [], endpoints: [], remote: [], filter: '', persistent: false },
    apply(data) {
      // 远端模型列表 / 端点配置 / 持久化状态由各接口分别维护，响应缺字段时沿用现有值。
      const remote = this.data.remote || [];
      const filter = this.data.filter || '';
      const endpoints = data.endpoints || this.data.endpoints || [];
      const persistent = typeof data.persistent === 'boolean' ? data.persistent : (this.data.persistent || false);
      this.data = { current: data.current || '', models: data.models || [], endpoints, remote, filter, persistent };
      state.currentModel = this.data.current;
      state.models = this.data.models;
      renderModelList();
      if ($('sideModelName')) $('sideModelName').textContent = state.currentModel || '未配置';
    },
    async load() {
      try {
        const data = await apiJSON('/api/models');
        this.apply(data);
      } catch (e) { toast('读取模型配置失败: ' + e.message, 'error'); }
      this.render();
    },
    render() {
      const el = $('wb-models'); if (!el) return;
      const { current, models, endpoints, remote, persistent } = this.data;
      const epMap = new Map((endpoints || []).map((e) => [e.model, e]));
      const list = models.map((m) => {
        const ep = epMap.get(m) || {};
        const isCur = m === current;
        const base = ep.base_url || '默认端点';
        return `<div class="model-card ${isCur ? 'active' : ''}">
          <div class="model-card-head">
            <span class="model-card-name">${escapeHtml(m)}</span>
            <span class="model-badges">${isCur ? '<span class="model-badge ok">当前使用</span>' : ''}${ep.custom ? '<span class="model-badge">自定义</span>' : ''}${ep.has_api_key ? '<span class="model-badge">独立密钥</span>' : ''}</span>
          </div>
          <div class="model-card-url" title="${escapeHtml(base)}">${escapeHtml(base)}</div>
          ${isCur ? '' : `<div class="model-card-actions">
            <button class="ghost-btn mini" data-model-use="${escapeHtml(m)}" type="button">设为当前</button>
            <button class="danger-btn mini" data-model-rm="${escapeHtml(m)}" type="button">移除</button>
          </div>`}
        </div>`;
      }).join('') || '<div class="pane-sub">暂无可用模型</div>';
      const remoteBlock = (remote && remote.length) ? `
        <div class="model-remote">
          <div class="section-title">服务端模型列表（共 ${remote.length} 个）</div>
          <div class="pane-sub">来自当前端点的 <code>GET /v1/models</code>，点击「添加」即可加入可选模型，复用默认端点与密钥。</div>
          <input type="text" id="modelRemoteFilter" placeholder="按模型 ID 筛选" autocomplete="off" spellcheck="false" value="${escapeHtml(this.data.filter || '')}">
          <div class="model-cards" id="modelRemoteCards"></div>
        </div>` : '';
      el.innerHTML = `
        <div class="pane-toolbar"><div><div class="section-title">模型配置</div>
          <div class="pane-sub">当前模型：<code>${escapeHtml(current || '未配置')}</code> · ${persistent ? '<span class="model-badge ok">已启用 models.json 持久化</span>' : '自定义端点仅保存在当前运行进程'}</div></div>
          <div class="model-toolbar-actions">
            <button class="ghost-btn" id="btnModelsFetch" type="button">获取服务端模型</button>
            <button class="ghost-btn" id="btnModelsSync" type="button">同步到可选列表</button>
            ${persistent ? '' : '<button class="ghost-btn" id="btnModelsStore" type="button">启用持久化</button>'}
            <button class="ghost-btn" id="btnModelsRefresh" type="button">刷新</button>
          </div></div>
        <div class="model-cards">${list}</div>
        ${remoteBlock}
        <div class="model-remote">
          <div class="section-title">从指定端点获取模型列表</div>
          <div class="pane-sub">仅拉取 <code>GET /v1/models</code> 列表，不改动当前生效端点；密钥只用于本次请求。</div>
          <input type="text" id="modelFetchBase" placeholder="Base URL，如 https://api.example.com/v1" autocomplete="off" spellcheck="false">
          <input type="password" id="modelFetchKey" placeholder="API Key（可选，仅本次请求使用）" autocomplete="off">
          <div class="model-add-foot">
            <span class="pane-sub">需核心提供 FetchRemoteModelsFrom 能力。</span>
            <button class="ghost-btn" id="btnModelsFetchFrom" type="button">拉取列表</button>
          </div>
        </div>
        <div class="model-add">
          <div class="section-title">添加模型</div>
          <input type="text" id="modelAddName" placeholder="模型名称，如 deepseek-chat" autocomplete="off" spellcheck="false">
          <input type="text" id="modelAddBase" placeholder="接口地址 Base URL（可选，如 https://api.example.com/v1）" autocomplete="off" spellcheck="false">
          <input type="password" id="modelAddKey" placeholder="API Key（可选，仅内存保存）" autocomplete="off">
          <div class="model-add-foot">
            <span class="pane-sub">不填地址与密钥时复用当前默认端点。</span>
            <button class="primary-btn" id="btnAddModel" type="button">添加模型</button>
          </div>
        </div>`;
      el.onclick = async (e) => {
        if (e.target.id === 'btnModelsRefresh') { this.load(); return; }
        if (e.target.id === 'btnModelsFetch') { await this.fetchRemote(); return; }
        if (e.target.id === 'btnModelsSync') { await this.sync(); return; }
        if (e.target.id === 'btnModelsStore') { await this.enableStore(); return; }
        if (e.target.id === 'btnModelsFetchFrom') { await this.fetchFrom(); return; }
        if (e.target.id === 'btnAddModel') { await this.add(); return; }
        const addRemoteBtn = e.target.closest('[data-model-fetch-add]');
        if (addRemoteBtn) {
          const item = (this.data.remote || [])[Number(addRemoteBtn.dataset.modelFetchAdd)];
          if (item) await this.addRemote(item.id);
          return;
        }
        const useBtn = e.target.closest('[data-model-use]');
        if (useBtn) { await switchModel(useBtn.dataset.modelUse); await this.load(); return; }
        const rmBtn = e.target.closest('[data-model-rm]');
        if (rmBtn) {
          try {
            const data = await apiJSON('/api/models/remove', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ model: rmBtn.dataset.modelRm }) });
            this.apply(data); this.render(); toast('已移除模型：' + rmBtn.dataset.modelRm, 'success');
          } catch (err) { toast('移除失败: ' + err.message, 'error'); }
        }
      };
      const nameInput = $('modelAddName');
      if (nameInput) nameInput.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); this.add(); } });
      const filterInput = $('modelRemoteFilter');
      if (filterInput) filterInput.addEventListener('input', (e) => { this.data.filter = e.target.value || ''; this.renderRemoteCards(); });
      this.renderRemoteCards();
    },
    // 只重绘远端列表卡片，避免筛选输入时整页重绘导致输入框失焦。
    renderRemoteCards() {
      const box = $('modelRemoteCards'); if (!box) return;
      const remote = this.data.remote || [];
      const filter = (this.data.filter || '').trim().toLowerCase();
      const matched = remote.map((m, idx) => ({ m, idx })).filter(({ m }) => !filter || (m.id || '').toLowerCase().includes(filter));
      const shown = matched.slice(0, 60);
      const local = new Set(this.data.models || []);
      box.innerHTML = shown.map(({ m, idx }) => {
        const added = local.has(m.id);
        return `<div class="model-card">
          <div class="model-card-head">
            <span class="model-card-name">${escapeHtml(m.id)}</span>
            <span class="model-badges">${added ? '<span class="model-badge ok">已添加</span>' : ''}${m.owned_by ? `<span class="model-badge">${escapeHtml(m.owned_by)}</span>` : ''}</span>
          </div>
          ${(m.name && m.name !== m.id) ? `<div class="model-card-url">${escapeHtml(m.name)}</div>` : ''}
          ${added ? '' : `<div class="model-card-actions"><button class="ghost-btn mini" data-model-fetch-add="${idx}" type="button">添加</button></div>`}
        </div>`;
      }).join('') || '<div class="pane-sub">没有匹配的模型</div>';
      if (matched.length > shown.length) {
        box.insertAdjacentHTML('beforeend', `<div class="pane-sub">仅显示前 ${shown.length} 个，共匹配 ${matched.length} 个，可输入关键词继续筛选</div>`);
      }
    },
    // 兼容两种核心响应：模型 ID 字符串数组，或 {id,name,owned_by} 对象数组。
    normalizeRemote(list) {
      return (list || []).map((m) => (
        typeof m === 'string'
          ? { id: m }
          : { id: (m && m.id) || '', name: (m && m.name) || '', owned_by: (m && m.owned_by) || '' }
      )).filter((m) => m.id);
    },
    async fetchRemote() {
      const btn = $('btnModelsFetch');
      if (btn) { btn.disabled = true; btn.textContent = '获取中…'; }
      try {
        const data = await apiJSON('/api/models/remote');
        this.data.remote = this.normalizeRemote(data.models);
        if (typeof data.persistent === 'boolean') this.data.persistent = data.persistent;
        this.data.filter = '';
        this.render();
        toast(`获取到 ${this.data.remote.length} 个服务端模型`, 'success');
      } catch (e) {
        toast('获取服务端模型失败: ' + e.message, 'error');
        if (btn && btn.isConnected) { btn.disabled = false; btn.textContent = '获取服务端模型'; }
      }
    },
    // 同步：拉取远端并增量并入可选列表，核心合入 SyncRemoteModels 后自动落盘。
    async sync() {
      const btn = $('btnModelsSync');
      if (btn) { btn.disabled = true; btn.textContent = '同步中…'; }
      try {
        const data = await apiJSON('/api/models/sync', { method: 'POST' });
        this.apply(data); this.render();
        toast(`已同步 ${data.added || 0} 个新模型到可选列表`, 'success');
      } catch (e) {
        toast('同步失败: ' + e.message, 'error');
        if (btn && btn.isConnected) { btn.disabled = false; btn.textContent = '同步到可选列表'; }
      }
    },
    // 持久化：启用核心的 ~/.goagent/models.json 存储；核心未合入时会给出明确提示。
    async enableStore() {
      try {
        const data = await apiJSON('/api/models/store', { method: 'POST' });
        this.apply(data); this.render();
        toast('已启用模型配置持久化', 'success');
      } catch (e) { toast('启用持久化失败: ' + e.message, 'error'); }
    },
    async fetchFrom() {
      const base = (($('modelFetchBase') && $('modelFetchBase').value) || '').trim();
      const key = (($('modelFetchKey') && $('modelFetchKey').value) || '').trim();
      if (!base) { toast('请输入接口地址', 'info'); return; }
      const btn = $('btnModelsFetchFrom');
      if (btn) { btn.disabled = true; btn.textContent = '拉取中…'; }
      try {
        const data = await apiJSON('/api/models/fetch', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ base_url: base, api_key: key }) });
        this.data.remote = this.normalizeRemote(data.models);
        this.data.filter = '';
        this.render();
        toast(`从指定端点获取到 ${this.data.remote.length} 个模型`, 'success');
      } catch (e) {
        toast('拉取失败: ' + e.message, 'error');
        if (btn && btn.isConnected) { btn.disabled = false; btn.textContent = '拉取列表'; }
      }
    },
    async addRemote(model) {
      try {
        const data = await apiJSON('/api/models/add', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ model }) });
        this.apply(data); this.render();
        toast(`已添加模型：${model}（点击「设为当前」启用）`, 'success');
      } catch (err) { toast('添加失败: ' + err.message, 'error'); }
    },
    async add() {
      const model = (($('modelAddName') && $('modelAddName').value) || '').trim();
      const base = (($('modelAddBase') && $('modelAddBase').value) || '').trim();
      const key = (($('modelAddKey') && $('modelAddKey').value) || '').trim();
      if (!model) { toast('请输入模型名称', 'info'); return; }
      try {
        const data = await apiJSON('/api/models/add', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ model, base_url: base, api_key: key }) });
        this.apply(data); this.render();
        toast(`已添加模型：${model}（点击「设为当前」启用）`, 'success');
      } catch (err) { toast('添加失败: ' + err.message, 'error'); }
    },
  };

  async function loadMeta() {
    try {
      const meta = await apiJSON('/api/meta');
      Platform.init(meta.mode || 'web');
      $('sbWorkdir').textContent = meta.workdir || 'workspace';
      state.workdir = meta.workdir || '';
      state.currentModel = meta.model || '';
      state.models = meta.models || [];
      if ($('sideModelName')) $('sideModelName').textContent = state.currentModel || '未配置';
      state.permissionMode = meta.permission_mode || 'ask';
      state.fastL1Granted = !!meta.fast_l1_granted;
      state.riskyTools = meta.risky_tools || [];
      state.sessionAllowed = meta.session_allowed || [];
      renderModelList(); renderPermissionUI();
      updateRagBadge(meta.rag); updateMetricsBadge(meta.metrics);
      updateContextPill(meta.context_tokens || 0, meta.max_context_tokens || 24000);
    } catch {}
  }

  function updateRagBadge(rag) {
    if (!rag) return;
    const txt = rag.enable ? `RAG · ${rag.chunks} 片段` : 'RAG 关闭';
    $('sbRag').textContent = txt;
  }
  function updateMetricsBadge(m) { if (m) $('sbTokens').textContent = `Tokens: ${m.total_tokens || 0}`; }

  async function loadTools() {
    try {
      const data = await apiJSON('/api/tools');
      const tools = data.tools || [];
      $('sbTools').textContent = `工具: ${tools.length}`;
      $('wb-tools').innerHTML = tools.length
        ? tools.map((t) => `<div class="tool-list-item"><div class="tool-list-name">${escapeHtml(t.name)}</div><div class="tool-list-desc">${escapeHtml(t.description)}</div></div>`).join('')
        : '<p class="pane-sub">暂无工具</p>';
    } catch {}
  }

  async function refreshMetrics() {
    try {
      const m = await apiJSON('/api/metrics');
      updateMetricsBadge(m);
      const rows = Object.entries(m.tools || {}).map(([name, st]) => {
        const rate = st.calls > 0 ? Math.round((st.success / st.calls) * 100) : 100;
        return `<div class="tool-list-item"><div class="tool-list-name">${escapeHtml(name)}</div><div class="tool-list-desc">调用 ${st.calls} · 成功率 ${rate}% · 平均 ${Math.round(st.avg_duration_ms)} ms</div></div>`;
      }).join('') || '<p class="pane-sub">暂无调用记录</p>';
      $('metricsContent').innerHTML = `
        <div class="metrics-grid">
          <div class="metric-box"><div class="metric-label">总请求</div><div class="metric-val">${m.total_requests}</div></div>
          <div class="metric-box"><div class="metric-label">失败数</div><div class="metric-val">${m.failed_requests}</div></div>
          <div class="metric-box"><div class="metric-label">平均延迟</div><div class="metric-val">${Math.round(m.avg_latency_ms || 0)} ms</div></div>
          <div class="metric-box"><div class="metric-label">Total Tokens</div><div class="metric-val">${m.total_tokens}</div></div>
          <div class="metric-box"><div class="metric-label">缓存命中 Tokens</div><div class="metric-val">${m.cached_prompt_tokens || 0}</div></div>
          <div class="metric-box"><div class="metric-label">缓存创建 Tokens</div><div class="metric-val">${m.cache_creation_tokens || 0}</div></div>
          <div class="metric-box"><div class="metric-label">缓存命中率</div><div class="metric-val">${((m.cache_hit_rate || 0) * 100).toFixed(1)}%</div></div>
        </div>${rows}`;
    } catch {}
  }
  $('btnRefreshMetrics').addEventListener('click', refreshMetrics);

  async function loadRagDir() { try { const st = await apiJSON('/api/rag/status'); $('ragDirInput').value = st.dir || ''; } catch {} }
  $('confirmRagSave').addEventListener('click', async () => {
    try {
      const st = await apiJSON('/api/rag/dir', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ dir: $('ragDirInput').value.trim() }) });
      updateRagBadge(st); await loadTools(); toast('知识库索引已更新', 'success');
    } catch (e) { toast('失败: ' + e.message, 'error'); }
  });
  async function loadPrompt() { try { const d = await apiJSON('/api/prompt'); $('promptTextarea').value = d.prompt || ''; } catch {} }
  $('confirmPromptSave').addEventListener('click', async () => {
    try {
      await apiJSON('/api/prompt', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ prompt: $('promptTextarea').value }) });
      toast('系统提示词已更新', 'success');
    } catch (e) { toast('保存失败: ' + e.message, 'error'); }
  });

  // Sessions
  async function loadSessions() {
    try {
      const data = await apiJSON('/api/sessions');
      state.sessions = data.sessions || [];
      state.currentSessionId = data.current || null;
      renderSessions();
    } catch {}
  }

  // 通用浮层菜单定位：贴齐触发按钮右缘，视口内越界自动翻转
  function placeFloatingMenu(menu, anchor, minWidth) {
    const w = Math.max(minWidth || 190, menu.offsetWidth || 0);
    const r = anchor.getBoundingClientRect();
    const left = Math.min(window.innerWidth - w - 8, Math.max(8, r.right - w));
    let top = r.bottom + 4;
    if (top + menu.offsetHeight > window.innerHeight - 8) top = Math.max(8, r.top - menu.offsetHeight - 4);
    menu.style.left = left + 'px';
    menu.style.top = top + 'px';
  }

  function closeSessionMenu() {
    const m = $('sessionMenu');
    if (m) { m.classList.remove('open'); m.style.display = 'none'; }
  }

  function sessionRow(s) {
    const item = document.createElement('div');
    const renaming = state.pendingRenameId === s.id;
    item.className = 'session-item' + (s.id === state.currentSessionId ? ' active' : '') + (s.archived ? ' archived' : '');
    item.dataset.sessionId = s.id;
    const sub = [s.updated_at || '', s.archived ? '已归档' : ''].filter(Boolean).join(' · ');
    item.innerHTML = `
      <svg class="session-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/></svg>
      <div class="session-info">
        <div class="session-title">${renaming ? '' : escapeHtml(s.title || '未命名会话')}</div>
        <div class="session-sub">${escapeHtml(sub)}</div>
      </div>
      <button class="session-more" type="button" title="会话操作" aria-label="会话操作">
        <svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor"><circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/></svg>
      </button>`;
    if (renaming) {
      const input = document.createElement('input');
      input.type = 'text';
      input.className = 'session-rename-input';
      input.value = s.title || '';
      input.maxLength = 60;
      input.setAttribute('aria-label', '会话标题');
      item.querySelector('.session-title').appendChild(input);
      const finish = async (save) => {
        if (state.pendingRenameId !== s.id) return;
        state.pendingRenameId = null;
        const next = input.value.trim();
        if (save && next && next !== s.title) {
          try {
            await apiJSON('/api/sessions/rename', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: s.id, title: next }) });
            s.title = next;
            toast('已重命名', 'success');
          } catch (err) { toast('重命名失败: ' + err.message, 'error'); }
        }
        renderSessions();
      };
      input.addEventListener('click', (e) => e.stopPropagation());
      input.addEventListener('keydown', (e) => {
        e.stopPropagation();
        if (e.key === 'Enter') { e.preventDefault(); finish(true); }
        else if (e.key === 'Escape') { e.preventDefault(); finish(false); }
      });
      input.addEventListener('blur', () => finish(true));
      setTimeout(() => { input.focus(); input.select(); }, 20);
    }
    item.addEventListener('click', (e) => {
      if (e.target.closest('.session-more') || e.target.closest('.session-rename-input')) return;
      switchSession(s.id);
    });
    item.querySelector('.session-more').addEventListener('click', (e) => {
      e.stopPropagation();
      openSessionMenu(e.currentTarget, s);
    });
    return item;
  }

  function renderSessions() {
    const list = $('sessionList'); if (!list) return;
    list.innerHTML = '';
    const active = state.sessions.find((s) => s.id === state.currentSessionId);
    $('currentSessionTitle').textContent = active ? active.title : '默认会话';
    const live = state.sessions.filter((s) => !s.archived);
    const archived = state.sessions.filter((s) => s.archived);
    if (!live.length && !archived.length) {
      list.innerHTML = '<div class="session-empty-tip">尚无会话 · 点击上方 + 新建</div>';
    } else {
      live.forEach((s) => list.appendChild(sessionRow(s)));
      if (archived.length) {
        const head = document.createElement('div');
        head.className = 'session-archived-head' + (state.archivedOpen ? ' open' : '');
        head.innerHTML = `<svg class="caret" width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2"><polyline points="9 6 15 12 9 18"/></svg><span>已归档</span><span class="session-archived-count">${archived.length}</span>`;
        head.addEventListener('click', () => { state.archivedOpen = !state.archivedOpen; renderSessions(); });
        list.appendChild(head);
        if (state.archivedOpen) archived.forEach((s) => list.appendChild(sessionRow(s)));
      }
    }
    SessionTabs.render();
  }

  function openSessionMenu(btn, s) {
    const menu = $('sessionMenu'); if (!menu) return;
    const icons = {
      edit: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M12 20h9"/><path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4z"/></svg>',
      archive: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><rect x="3" y="3" width="18" height="5" rx="1"/><path d="M5 8v11a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1V8"/><path d="M10 12h4"/></svg>',
      unarchive: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><rect x="3" y="3" width="18" height="5" rx="1"/><path d="M5 8v11a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1V8"/><path d="M12 18v-6"/><polyline points="9 15 12 12 15 15"/></svg>',
      trash: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><polyline points="3 6 5 6 21 6"/><path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/></svg>',
    };
    const items = [
      { act: 'rename', icon: 'edit', label: '重命名' },
      s.archived ? { act: 'unarchive', icon: 'unarchive', label: '取消归档' } : { act: 'archive', icon: 'archive', label: '归档' },
      { act: 'delete', icon: 'trash', label: '删除', danger: true },
    ];
    menu.innerHTML = items.map((it) => `<button class="ws-menu-item ${it.danger ? 'danger' : ''}" type="button" data-session-menu="${it.act}">${icons[it.icon]}<span>${it.label}</span></button>`).join('');
    menu.classList.add('open');
    menu.style.display = 'flex';
    placeFloatingMenu(menu, btn, 170);
    menu.onclick = async (e) => {
      const item = e.target.closest('[data-session-menu]'); if (!item) return;
      const act = item.dataset.sessionMenu;
      closeSessionMenu();
      if (act === 'rename') {
        if (state.busy) { toast('当前有任务在执行中，完成后再试', 'info'); return; }
        state.pendingRenameId = s.id;
        renderSessions();
      } else if (act === 'archive' || act === 'unarchive') {
        const wasCurrent = s.id === state.currentSessionId;
        if (state.busy && wasCurrent) { toast('当前有任务在执行中，完成后再试', 'info'); return; }
        try {
          await apiJSON('/api/sessions/archive', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: s.id, archived: act === 'archive' }) });
          await loadSessions();
          if (wasCurrent && act === 'archive') {
            if (state.currentSessionId) { await loadSessionMessages(state.currentSessionId); }
            else { clearChatMessages(); updateContextPill(0); }
          }
          toast(act === 'archive' ? '已归档会话' : '已取消归档', 'success');
        } catch (err) { toast('操作失败: ' + err.message, 'error'); }
      } else if (act === 'delete') {
        state.pendingDeleteId = s.id;
        $('deleteModalDesc').textContent = `确定删除会话「${s.title}」吗？删除后不可恢复。`;
        openModal('deleteModal');
      }
    };
  }

  async function loadSessionMessages(id) {
    if (!id) return;
    try {
      const data = await apiJSON(`/api/sessions/${encodeURIComponent(id)}/messages`);
      renderHistoryMessages(data.messages || []);
      updateContextPill(data.context_tokens || 0);
    } catch {}
  }
  async function switchSession(id) {
    if (state.busy || id === state.currentSessionId) return;
    closeSessionMenu();
    try {
      await apiJSON('/api/sessions/switch', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id }) });
      state.currentSessionId = id; renderSessions(); await loadSessionMessages(id);
    } catch (e) { toast('切换失败: ' + e.message, 'error'); }
  }
  function triggerNewSessionModal() {
    if (state.busy) return;
    $('newSessionTitleInput').value = '';
    openModal('newSessionModal');
    setTimeout(() => $('newSessionTitleInput').focus(), 30);
  }
  $('btnNewSession').addEventListener('click', triggerNewSessionModal);
  $('confirmNewSession').addEventListener('click', async () => {
    const title = $('newSessionTitleInput').value.trim() || '新会话';
    try {
      const data = await apiJSON('/api/sessions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ title }) });
      closeModal('newSessionModal'); state.currentSessionId = data.id;
      state.archivedOpen = false;
      clearChatMessages(); updateContextPill(0); await loadSessions();
    } catch (e) { toast('新建失败: ' + e.message, 'error'); }
  });
  $('newSessionTitleInput').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('confirmNewSession').click(); });
  $('confirmDeleteSession').addEventListener('click', async () => {
    const id = state.pendingDeleteId; if (!id) return;
    try {
      await apiJSON('/api/sessions', { method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id }) });
      closeModal('deleteModal');
      state.pendingDeleteId = null;
      if (state.pendingRenameId === id) state.pendingRenameId = null;
      const wasCurrent = id === state.currentSessionId;
      await loadSessions();
      if (wasCurrent) {
        const next = state.sessions.find((s) => !s.archived);
        if (next) {
          try {
            await apiJSON('/api/sessions/switch', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: next.id }) });
            state.currentSessionId = next.id;
            renderSessions();
            await loadSessionMessages(next.id);
          } catch { clearChatMessages(); updateContextPill(0); }
        } else {
          clearChatMessages(); updateContextPill(0);
          try {
            const created = await apiJSON('/api/sessions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ title: '新会话' }) });
            state.currentSessionId = created.id || null;
            await loadSessions();
          } catch {}
        }
      }
      toast('已删除', 'success');
    } catch (e) { toast('删除失败: ' + e.message, 'error'); }
  });
  document.addEventListener('click', (e) => {
    const menu = $('sessionMenu');
    if (menu && menu.classList.contains('open') && !e.target.closest('#sessionMenu') && !e.target.closest('.session-more')) closeSessionMenu();
  });
  window.addEventListener('resize', () => closeSessionMenu());
  if ($('sessionList')) $('sessionList').addEventListener('scroll', () => closeSessionMenu(), true);

  $('btnTheme').addEventListener('click', () => applyTheme(state.theme === 'dark' ? 'light' : 'dark'));

  // Attachments
  function renderAttachments() {
    const strip = $('attachStrip'); strip.innerHTML = '';
    state.attachments.forEach((att, idx) => {
      const chip = document.createElement('div'); chip.className = 'attach-chip';
      if (att.mime && att.mime.startsWith('image/')) { const img = document.createElement('img'); img.src = att.base64; chip.appendChild(img); }
      const span = document.createElement('span'); span.textContent = att.name; chip.appendChild(span);
      const rm = document.createElement('button'); rm.type = 'button'; rm.textContent = '×';
      rm.addEventListener('click', () => { state.attachments.splice(idx, 1); renderAttachments(); });
      chip.appendChild(rm); strip.appendChild(chip);
    });
  }
  async function uploadFiles(files) {
    if (!files || !files.length) return;
    const form = new FormData(); Array.from(files).forEach((f) => form.append('files', f));
    try {
      const data = await apiJSON('/api/upload', { method: 'POST', body: form });
      (data.files || []).forEach((f) => state.attachments.push({ name: f.name, mime: f.mime, base64: f.url }));
      renderAttachments();
    } catch (err) { toast('上传失败: ' + err.message, 'error'); }
  }
  // 添加附件：桌面端走原生文件多选对话框（files.pick），Web 端走浏览器文件选择
  async function pickAttachments() {
    if (Platform.has('native-files')) {
      const res = await HostBridge.call('files.pick');
      const files = (res && res.ok && res.files) || [];
      if (!files.length) return;
      files.forEach((f) => state.attachments.push({ name: f.name, mime: f.mime, base64: f.url }));
      renderAttachments();
      toast(`已添加 ${files.length} 个附件`, 'success');
      return;
    }
    $('fileInput').click();
  }
  $('btnAttach').addEventListener('click', pickAttachments);
  $('fileInput').addEventListener('change', async (e) => { await uploadFiles(e.target.files); $('fileInput').value = ''; });
  $('inputBox').addEventListener('paste', async (e) => {
    const imgs = Array.from(e.clipboardData?.items || []).filter((it) => it.type.startsWith('image/')).map((it) => it.getAsFile()).filter(Boolean);
    if (imgs.length > 0) { e.preventDefault(); await uploadFiles(imgs); }
  });

  // Confirm Bar & Queue
  // 根据 confirm 事件里的风控 tier / reason 刷新审批条：
  // - L2 极高危：隐藏「始终允许」与快速放行，强制逐次确认
  // - 快速模式下的 L1：展示「允许并放行全部非高危」主按钮
  function updateConfirmBar(payload) {
    const tier = payload.tier || '';
    const meta = RISK_TIER_META[tier] || null;
    const isL2 = tier === 'L2_CRITICAL';
    const isFast = state.permissionMode === 'fast';
    state.confirmTier = tier;
    state.confirmReason = payload.reason || '';
    const tierEl = $('confirmTier');
    if (tierEl) {
      if (meta) { tierEl.hidden = false; tierEl.textContent = meta.label; tierEl.className = `confirm-tier ${meta.cls}`; }
      else { tierEl.hidden = true; }
    }
    const reasonEl = $('confirmReason');
    if (reasonEl) {
      const r = String(payload.reason || '').trim();
      reasonEl.hidden = !r;
      reasonEl.textContent = r ? `风控判定：${r}` : '';
    }
    const hint = $('confirmHint');
    if (hint) {
      if (isL2) hint.textContent = '极高危操作 · 必须逐次确认（快速 / 自动模式不适用）';
      else if (isFast) hint.textContent = state.fastL1Granted ? '快速模式已放行非高危' : '快速模式：确认后本会话非高危操作自动放行';
      else hint.textContent = '确认后执行';
    }
    const fastBtn = $('btnApproveFast');
    if (fastBtn) {
      fastBtn.hidden = !(isFast && !isL2 && !state.fastL1Granted);
      fastBtn.title = '允许本次，并放行本会话全部 L1 非高危操作（L2 极高危仍需逐次确认）';
    }
    const alwaysBtn = $('btnApproveAlways');
    if (alwaysBtn) {
      alwaysBtn.hidden = isL2;
      alwaysBtn.title = isL2 ? '极高危操作不可加入会话白名单' : '本会话内始终允许该工具';
    }
    $('confirmBar').classList.toggle('l2', isL2);
  }

  async function submitConfirm(approved, alwaysAllow = false, fastAllow = false) {
    const confirmId = state.pendingConfirmId; if (!confirmId) return;
    const reason = $('confirmDenyReason').value.trim();
    $('confirmBar').hidden = true; state.pendingConfirmId = null;
    try {
      const res = await apiJSON('/api/confirm', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ confirm_id: confirmId, approved, reason, always_allow: alwaysAllow, fast_allow: fastAllow }),
      });
      if (res.session_allowed) state.sessionAllowed = res.session_allowed;
      if (typeof res.fast_l1_granted === 'boolean') {
        state.fastL1Granted = res.fast_l1_granted;
        if (res.fast_l1_applied) toast('已放行本会话全部非高危操作', 'success');
      }
      renderPermissionUI();
      if ($('wb-permissions').classList.contains('active')) renderPermissionsPane();
      TaskCenter.recordApproval(confirmId, approved, alwaysAllow || fastAllow, reason);
    } catch {}
  }
  $('btnApproveOnce').addEventListener('click', () => submitConfirm(true, false));
  $('btnApproveAlways').addEventListener('click', () => submitConfirm(true, true));
  const approveFastBtn = $('btnApproveFast');
  if (approveFastBtn) approveFastBtn.addEventListener('click', () => submitConfirm(true, false, true));
  $('btnDenyTool').addEventListener('click', () => submitConfirm(false, false));

  // Ask User & Plan Approval Cards
  function renderAskUserBar(payload) {
    const askId = payload.ask_id || '';
    const questions = Array.isArray(payload.questions) ? payload.questions : [];
    if (!askId || questions.length === 0) return;

    state.pendingAskId = askId;
    state.pendingAskQuestions = questions;
    const body = $('askUserBody');
    body.innerHTML = '';

    const hasMulti = questions.some((q) => !!q.multi_select);
    $('askUserHint').textContent = hasMulti ? '支持多选或输入自定义回答' : '点击选项或输入自定义回答';

    questions.forEach((q, qIdx) => {
      const item = document.createElement('div');
      item.className = 'ask-q-item';
      item.dataset.qIdx = String(qIdx);

      const title = document.createElement('div');
      title.className = 'ask-q-title';
      const titleText = document.createElement('span');
      titleText.textContent = q.question || `问题 ${qIdx + 1}`;
      const tag = document.createElement('span');
      tag.className = 'ask-q-tag';
      tag.textContent = q.multi_select ? '多选' : '单选';
      title.appendChild(titleText);
      title.appendChild(tag);
      item.appendChild(title);

      const opts = Array.isArray(q.options) ? q.options : [];
      if (opts.length > 0) {
        const optWrap = document.createElement('div');
        optWrap.className = 'ask-options';
        opts.forEach((optText) => {
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'ask-option';
          btn.textContent = optText;
          btn.addEventListener('click', () => {
            if (q.multi_select) {
              btn.classList.toggle('selected');
            } else {
              const wasSelected = btn.classList.contains('selected');
              optWrap.querySelectorAll('.ask-option').forEach((el) => el.classList.remove('selected'));
              if (!wasSelected) btn.classList.add('selected');
            }
          });
          optWrap.appendChild(btn);
        });
        item.appendChild(optWrap);
      }

      const customInput = document.createElement('input');
      customInput.type = 'text';
      customInput.className = 'ask-custom-input';
      customInput.placeholder = opts.length > 0 ? '或其他补充说明（可选）' : '请输入你的回答';
      customInput.addEventListener('keydown', (e) => {
        if (e.key === 'Enter' && !e.isComposing) {
          e.preventDefault();
          submitAskUser(false);
        }
      });
      item.appendChild(customInput);
      body.appendChild(item);
    });

    $('askUserBar').hidden = false;
  }

  async function submitAskUser(skipped = false) {
    const askId = state.pendingAskId;
    const questions = state.pendingAskQuestions || [];
    if (!askId) return;

    const answers = {};
    let hasAnyAnswer = false;
    const items = $('askUserBody').querySelectorAll('.ask-q-item');
    questions.forEach((q, idx) => {
      const qKey = q.question || `问题 ${idx + 1}`;
      if (skipped) {
        answers[qKey] = '跳过，请按合理默认决定';
        return;
      }
      const item = items[idx];
      const selected = item ? Array.from(item.querySelectorAll('.ask-option.selected')).map((el) => el.textContent.trim()).filter(Boolean) : [];
      const custom = item ? (item.querySelector('.ask-custom-input')?.value || '').trim() : '';
      const combined = custom ? (selected.length > 0 ? [...selected, custom].join('、') : custom) : selected.join('、');
      if (combined) {
        hasAnyAnswer = true;
        answers[qKey] = combined;
      } else {
        answers[qKey] = '';
      }
    });

    if (!skipped && !hasAnyAnswer) {
      toast('请至少选择一个选项或填写回答', 'warning');
      return;
    }

    $('askUserBar').hidden = true;
    state.pendingAskId = null;
    state.pendingAskQuestions = [];
    try {
      await apiJSON('/api/ask_user', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ ask_id: askId, answers }),
      });
    } catch (e) {
      toast('提交回答失败: ' + e.message, 'error');
    }
  }
  $('btnAskSubmit').addEventListener('click', () => submitAskUser(false));
  $('btnAskSkip').addEventListener('click', () => submitAskUser(true));

  function renderPlanApprovalBar(payload) {
    if (!payload.plan_id) return;
    state.pendingPlanId = payload.plan_id;
    $('planApprovalContent').textContent = payload.plan || '';
    $('planFeedbackInput').value = '';
    $('planApprovalBar').hidden = false;
  }

  async function submitPlanApproval(approved) {
    const planId = state.pendingPlanId;
    if (!planId) return;
    const feedback = $('planFeedbackInput').value.trim();
    $('planApprovalBar').hidden = true;
    state.pendingPlanId = null;
    try {
      await apiJSON('/api/plan/approve', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ plan_id: planId, approved, feedback }),
      });
    } catch (e) {
      toast('提交规划审批失败: ' + e.message, 'error');
    }
  }
  $('btnPlanApprove').addEventListener('click', () => submitPlanApproval(true));
  $('btnPlanReject').addEventListener('click', () => submitPlanApproval(false));

  function updateQueueUI(count, steered = false) {
    state.queuedCount = count;
    $('queueStrip').hidden = count <= 0;
    if (count > 0) {
      if (steered) {
        $('queueText').textContent = count > 1
          ? `已发送 ${count} 条插话，正在打断当前步骤并转向…`
          : '已发送插话，正在打断当前步骤并转向…';
      } else {
        $('queueText').textContent = `已排队 ${count} 条插队引导消息，将在当前步骤后注入`;
      }
    }
  }
  $('btnClearQueue').addEventListener('click', async () => {
    try { await apiJSON('/api/chat/queue', { method: 'DELETE' }); updateQueueUI(0); } catch {}
  });

  function setBusy(busy) {
    state.busy = busy;
    $('btnStop').hidden = !busy;
    if (!busy) {
      $('confirmBar').hidden = true; state.pendingConfirmId = null; state.confirmTier = ''; state.confirmReason = '';
      $('askUserBar').hidden = true; state.pendingAskId = null; state.pendingAskQuestions = [];
      $('planApprovalBar').hidden = true; state.pendingPlanId = null;
      updateQueueUI(0);
    }
  }
  $('btnStop').addEventListener('click', () => { if (state.abortCtrl) state.abortCtrl.abort(); });

  async function sendMessage(overrideText) {
    const text = (overrideText != null ? overrideText : $('inputBox').value).trim();
    if (!text) return;
    hideMentionPopover();

    const atts = state.attachments.slice();
    state.attachments = []; renderAttachments();
    if (overrideText == null) { $('inputBox').value = ''; autoResizeInput(); }

    if (state.busy) {
      try {
        const res = await apiJSON('/api/chat/queue', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ message: text, attachments: atts, mode: 'steer' }) });
        updateQueueUI(res.queued || 1, !!res.steered);
      } catch (e) { toast('插队失败: ' + e.message, 'error'); }
      return;
    }

    appendUserMessage(text, atts);
    let currentTurn = createAssistantTurn(text);
    state.abortCtrl = new AbortController();
    setBusy(true);

    try {
      const res = await fetch('/api/chat/stream', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ message: text, attachments: atts }), signal: state.abortCtrl.signal,
      });
      if (!res.ok) throw new Error((await res.text()) || `HTTP ${res.status}`);

      const reader = res.body.getReader();
      const decoder = new TextDecoder('utf-8');
      let buf = '';

      const dispatchEvent = (eventName, dataStr) => {
        if (!dataStr) return;
        let payload = {};
        try { payload = JSON.parse(dataStr); } catch {}
        switch (eventName) {
          case 'reasoning': if (payload.text) currentTurn.pushReasoning(payload.text); break;
          case 'chunk': if (payload.text) currentTurn.pushChunk(payload.text); break;
          case 'tool': currentTurn.upsertTool(payload); break;
          case 'failover': currentTurn.pushRetry(payload); break;
          case 'retry': currentTurn.pushRetry(payload); break;
          case 'steps': renderLiveSteps(payload.steps || []); break;
          case 'fs_changed': loadChanges(); loadFileTree(); loadWorkspaceFiles(); break;
          case 'injected':
            currentTurn.finish(true);
            appendUserMessage(payload.message || '', payload.attachments || []);
            updateQueueUI(Math.max(0, state.queuedCount - 1));
            currentTurn = createAssistantTurn(payload.message || '');
            break;
          case 'confirm':
            state.pendingConfirmId = payload.confirm_id;
            if (payload.permission_mode) state.permissionMode = payload.permission_mode;
            if (typeof payload.fast_l1_granted === 'boolean') state.fastL1Granted = payload.fast_l1_granted;
            $('confirmToolName').textContent = payload.name || '';
            $('confirmToolArgs').textContent = formatMaybeJSON(payload.arguments || '{}');
            $('confirmDenyReason').value = '';
            renderPermissionUI();
            updateConfirmBar(payload);
            $('confirmBar').hidden = false;
            break;
          case 'ask_user': renderAskUserBar(payload); break;
          case 'plan':
            if (payload.phase === 'approval_required' && payload.plan_id) renderPlanApprovalBar(payload);
            break;
          case 'metrics': updateMetricsBadge(payload); break;
          case 'context': updateContextPill(payload.tokens || 0, payload.max_tokens || 24000); break;
          case 'error': currentTurn.setError(payload.error || '执行出错'); break;
          case 'done': currentTurn.finish(); break;
        }
      };

      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        const blocks = buf.split('\n\n'); buf = blocks.pop() || '';
        for (const block of blocks) {
          let eventName = 'message'; const dataLines = [];
          for (const line of block.split('\n')) {
            if (line.startsWith('event:')) eventName = line.slice(6).trim();
            else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
          }
          if (dataLines.length > 0) dispatchEvent(eventName, dataLines.join('\n'));
        }
      }
      currentTurn.finish();
    } catch (e) {
      if (e.name === 'AbortError') currentTurn.abort();
      else currentTurn.setError('请求失败：' + e.message);
    } finally {
      setBusy(false); state.abortCtrl = null; loadSessions();
    }
  }

  function autoResizeInput() {
    const el = $('inputBox');
    el.style.height = 'auto';
    el.style.height = Math.min(el.scrollHeight, 160) + 'px';
  }

  $('inputBox').addEventListener('input', () => { autoResizeInput(); updateAutocomplete(); });
  $('inputBox').addEventListener('keydown', (e) => {
    if (state.mentionMode) {
      if (e.key === 'ArrowDown') { e.preventDefault(); state.mentionActiveIdx = (state.mentionActiveIdx + 1) % state.mentionItems.length; renderMentionPopover(); return; }
      if (e.key === 'ArrowUp') { e.preventDefault(); state.mentionActiveIdx = (state.mentionActiveIdx - 1 + state.mentionItems.length) % state.mentionItems.length; renderMentionPopover(); return; }
      if (e.key === 'Enter' || e.key === 'Tab') { e.preventDefault(); applyMentionItem(state.mentionActiveIdx); return; }
      if (e.key === 'Escape') { e.preventDefault(); hideMentionPopover(); return; }
    }
    if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); sendMessage(); }
  });
  $('btnSend').addEventListener('click', () => sendMessage());

  document.querySelectorAll('.quick-card').forEach((card) => {
    card.addEventListener('click', () => { const p = card.getAttribute('data-prompt'); if (p) sendMessage(p); });
  });

  document.addEventListener('keydown', (e) => {
    if ((e.ctrlKey || e.metaKey) && e.shiftKey && e.key.toLowerCase() === 'p') { e.preventDefault(); CmdPalette.toggle(); }
    else if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') { e.preventDefault(); triggerNewSessionModal(); }
    else if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'b') { e.preventDefault(); $('leftDock').classList.toggle('collapsed'); }
    else if (e.key === 'Escape') {
      hideMentionPopover(); $('modelPopover').hidden = true; CmdPalette.close();
      ['newSessionModal', 'deleteModal', 'workspaceModal'].forEach((id) => { if (!$(id).hidden) closeModal(id); });
    }
  });

  /* ============================================================
   * AXIS · 平台能力层与扩展体系（阶段 0–3）
   * 设计约束：
   *  1) 唯一平台判定源是 Platform.cap，组件用 data-cap 声明所需能力；
   *  2) 禁止在业务函数里散落 if (desktop)；
   *  3) 宿主原生动作统一走 HostBridge，未接桥接时给出明确反馈；
   *  4) 原生能力统一走 /api/native/*（server/bridge.go），三端端点语义一致；
   *     前端逻辑仍全部内聚在 ui/assets 内。
   * 功能取向参考 DeepSeek Harness：能力即插件、聊天式创造模式、
   * 任务进度可回看、审批可复核——但只做前端能自洽的部分，不伪造后端状态。
   * ============================================================ */

  const Platform = {
    mode: 'web',
    cap: {},
    // data-cap / 命令里的能力名是 kebab-case（native-window、host-fs），能力表内部是 camelCase
    capKey(name) {
      return String(name || '').replace(/-([a-z])/g, (_, c) => c.toUpperCase());
    },
    has(name) {
      return !!this.cap[this.capKey(name)] || !!this.cap[name];
    },
    init(mode) {
      this.mode = mode === 'desktop' ? 'desktop' : 'web';
      const app = this.mode === 'desktop';
      // 原生能力必须同时满足「桌面模式」与「原生桥探测成功」，避免仅凭 mode 点亮
      // 实际不可用的入口。appExtra 是纯前端增量，不依赖宿主桥。
      const bridged = app && HostBridge.available;
      this.cap = {
        hostFS: bridged,
        nativeWindow: bridged,
        desktopShell: bridged,
        nativeFiles: bridged,
        appExtra: app,
        allowShell: app,
        unrestrictedFS: app,
        hostBridge: HostBridge.available,
      };
      document.documentElement.dataset.platform = this.mode;
      const attachBtn = $('btnAttach');
      if (attachBtn) attachBtn.title = this.has('native-files') ? '添加附件（桌面原生文件选择）' : '添加附件';
      const closeBtn = $('winClose');
      if (closeBtn) closeBtn.title = this.has('native-window') ? '最小化到系统托盘' : '关闭';
      $('modeBadge').textContent = app ? 'DESKTOP' : 'WEB';
      $('sbHost').textContent = app ? '本地宿主' : '沙箱模式';
      document.querySelectorAll('[data-cap]').forEach((el) => {
        const need = (el.dataset.cap || '').split(/\s+/).filter(Boolean);
        const on = need.every((k) => this.has(k));
        el.classList.toggle('cap-off', !on);
        el.setAttribute('aria-hidden', String(!on));
      });
    },
  };

  const HostBridge = {
    // available 由统一桥端点探测决定（server/bridge.go 三端共用同一路由）：
    // 桌面端 ping 返回 {"native":true}，Web 端同样 200 但 native=false，
    // 不再靠 404 猜能力，也不依赖 Wails 注入对象。
    available: false,
    async ping() {
      try {
        const res = await fetch('/api/native/ping', { cache: 'no-store' });
        const data = await res.json().catch(() => ({}));
        return res.ok && data.native === true;
      } catch (_) {
        return false;
      }
    },
    async probe() {
      this.available = await this.ping();
      // 桌面端页面可能先于 Wails 宿主注入完成加载，未就绪时稍后重试一次，
      // 避免无边框窗口的窗控按钮一直不出现。
      if (!this.available && Platform.mode === 'desktop') {
        await new Promise((r) => setTimeout(r, 250));
        this.available = await this.ping();
      }
      // 桥就绪后重算能力表，点亮 native-window / host-fs 槽位。
      Platform.init(Platform.mode);
      if (this.available) this.syncWindowState();
      return this.available;
    },
    async syncWindowState() {
      if (!this.available) return;
      try {
        const res = await this.callRaw('window.state');
        const btn = $('winMaximize');
        if (res && res.ok && btn) {
          const max = !!res.maximized;
          btn.title = max ? '还原' : '最大化';
          btn.innerHTML = max
            ? '<svg width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"><rect x="2" y="3.5" width="6.5" height="6.5" rx="0.8"/><path d="M4 3.5V2.2a.8.8 0 0 1 .8-.8h5a.8.8 0 0 1 .8.8v5a.8.8 0 0 1-.8.8H8.5"/></svg>'
            : '<svg width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"><rect x="2" y="2" width="8" height="8" rx="0.8"/></svg>';
        }
      } catch (_) {}
    },
    async callRaw(action, args) {
      try {
        return await apiJSON('/api/native/call', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(args ? { action, args } : { action }),
        });
      } catch (e) {
        return { ok: false, error: e.message };
      }
    },
    bind() {
      const map = { winMinimize: 'window.minimize', winMaximize: 'window.maximize', winClose: 'window.close' };
      Object.keys(map).forEach((id) => {
        const el = $(id);
        if (el) el.addEventListener('click', async () => {
          await this.call(map[id]);
          if (map[id] === 'window.maximize') setTimeout(() => this.syncWindowState(), 60);
        });
      });
      // 无边框窗口：双击标题栏空白处切换最大化 / 还原（与原生标题栏行为一致）
      const titlebar = document.querySelector('.titlebar');
      if (titlebar) titlebar.addEventListener('dblclick', async (e) => {
        if (!this.available) return;
        if (e.target.closest('button, a, input, .no-drag')) return;
        await this.call('window.maximize');
        setTimeout(() => this.syncWindowState(), 60);
      });
      const addProj = $('btnAddProject');
      if (addProj) addProj.addEventListener('click', () => WorkspacePicker.open());
    },
    async call(action, args) {
      if (!this.available) {
        toast('原生能力不可用（需桌面宿主）：' + action, 'info');
        return { ok: false };
      }
      const res = await this.callRaw(action, args);
      if (!res.ok && res.error) toast('宿主调用失败：' + res.error, 'error');
      return res;
    },
  };

  // 工作区目录选择：桌面端弹原生目录对话框（workspace.pick），
  // Web 端浏览器无法打开系统对话框，改用服务端目录浏览（/api/workspace/*）。
  // 两端选完目录后都调用 /api/workspace/change，把目录交给 core 并刷新视图。
  const WorkspacePicker = {
    current: '',
    async open() {
      if (Platform.mode === 'desktop' && HostBridge.available) {
        const res = await HostBridge.call('workspace.pick');
        if (res && res.ok && res.path) await this.apply(res.path);
        return;
      }
      openModal('workspaceModal');
      await this.browse(state.workdir || '');
    },
    async apply(path) {
      if (!path) return false;
      try {
        const res = await apiJSON('/api/workspace/change', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ path }),
        });
        if (!res.ok) { toast('切换工作区失败：' + (res.error || '未知错误'), 'error'); return false; }
        await loadMeta();
        loadFileTree(); loadChanges(); loadWorkspaceFiles(); Projects.load();
        toast('工作区已切换：' + res.path, 'success');
        return true;
      } catch (e) {
        toast('切换工作区失败：' + e.message, 'error');
        return false;
      }
    },
    async browse(path) {
      const list = $('wsDirList');
      list.innerHTML = '<div class="ws-dir-empty">读取目录中…</div>';
      try {
        const data = await apiJSON('/api/workspace/browse' + (path ? '?path=' + encodeURIComponent(path) : ''));
        if (!data.ok) throw new Error(data.error || '无法读取目录');
        this.current = data.path;
        $('wsPathInput').value = data.path;
        $('wsCurrentPath').textContent = data.path;
        $('wsCurrentPath').title = data.path;

        const roots = $('wsRoots');
        roots.innerHTML = '';
        (data.roots || []).forEach((r) => {
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'ws-root' + (r.path === data.path ? ' active' : '');
          btn.textContent = r.name;
          btn.title = r.path;
          btn.addEventListener('click', () => this.browse(r.path));
          roots.appendChild(btn);
        });

        list.innerHTML = '';
        const rows = [];
        if (data.parent) rows.push({ name: '上一级', path: data.parent, up: true });
        (data.dirs || []).forEach((d) => rows.push(d));
        if (!rows.length) {
          list.innerHTML = '<div class="ws-dir-empty">没有可进入的子目录</div>';
          return;
        }
        rows.forEach((d) => {
          const row = document.createElement('button');
          row.type = 'button';
          row.className = 'ws-dir-row' + (d.up ? ' ws-dir-up' : '');
          row.title = d.path;
          row.innerHTML = `<span class="ws-dir-icon">${d.up ? '↑' : ''}</span><span class="ws-dir-name">${escapeHtml(d.name)}</span>`;
          row.addEventListener('click', () => this.browse(d.path));
          list.appendChild(row);
        });
      } catch (e) {
        list.innerHTML = `<div class="ws-dir-empty">${escapeHtml(e.message || '无法读取目录')}</div>`;
      }
    },
    bind() {
      $('wsGoBtn').addEventListener('click', () => this.browse($('wsPathInput').value.trim()));
      $('wsPathInput').addEventListener('keydown', (e) => {
        if (e.key === 'Enter') { e.preventDefault(); this.browse($('wsPathInput').value.trim()); }
        e.stopPropagation();
      });
      $('wsCancelBtn').addEventListener('click', () => closeModal('workspaceModal'));
      $('wsChooseBtn').addEventListener('click', async () => {
        if (!this.current) return;
        if (await this.apply(this.current)) closeModal('workspaceModal');
      });
      $('workspaceModal').addEventListener('click', (e) => { if (e.target.id === 'workspaceModal') closeModal('workspaceModal'); });
    },
  };

  // 侧栏「项目」列表：最近工作区（支持切换 / 在该项目新建对话 / 文件管理器 / 终端 / 移除）
  const Projects = {
    list: [],
    samePath(a, b) {
      const norm = (p) => String(p || '').replace(/\\/g, '/').replace(/\/+$/, '').toLowerCase();
      return norm(a) === norm(b);
    },
    nameOf(path) {
      const parts = String(path || '').replace(/\\/g, '/').split('/').filter(Boolean);
      return parts.length ? parts[parts.length - 1] : path;
    },
    async load() {
      try {
        const data = await apiJSON('/api/workspace/projects');
        this.list = data.projects || [];
        if (data.current) state.workdir = data.current;
        this.render();
      } catch {}
    },
    render() {
      const list = $('projectList'); if (!list) return;
      if (!this.list.length) {
        list.innerHTML = '<div class="proj-empty">暂无项目<br><span>点击右上角 + 添加工作区目录</span></div>';
        return;
      }
      list.innerHTML = '';
      this.list.forEach((p) => {
        const active = this.samePath(p.path, state.workdir);
        const row = document.createElement('div');
        row.className = 'project-item' + (active ? ' active' : '');
        row.title = p.path;
        row.innerHTML = `
          <svg class="project-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>
          <span class="project-name">${escapeHtml(p.name || this.nameOf(p.path))}</span>
          <span class="project-actions">
            <button class="proj-act" type="button" data-proj-act="more" title="更多操作" aria-label="更多操作">
              <svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor"><circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/></svg>
            </button>
            <button class="proj-act" type="button" data-proj-act="new" title="在该项目新建对话" aria-label="在该项目新建对话">
              <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 5v14M5 12h14"/></svg>
            </button>
          </span>`;
        row.addEventListener('click', (e) => {
          const actBtn = e.target.closest('[data-proj-act]');
          if (actBtn) {
            e.stopPropagation();
            if (actBtn.dataset.projAct === 'more') this.openMenu(actBtn, p);
            else this.newConversationIn(p.path);
            return;
          }
          if (!active) this.switchTo(p.path);
        });
        list.appendChild(row);
      });
    },
    async switchTo(path) {
      if (!path) return;
      if (this.samePath(path, state.workdir)) { toast('已经在该项目中', 'info'); return; }
      await WorkspacePicker.apply(path);
    },
    async newConversationIn(path) {
      if (state.busy) { toast('当前有任务在执行中，完成后再试', 'info'); return; }
      if (!this.samePath(path, state.workdir)) {
        const ok = await WorkspacePicker.apply(path);
        if (!ok) return;
      }
      triggerNewSessionModal();
    },
    closeMenu() { const m = $('projectMenu'); if (m) { m.classList.remove('open'); m.style.display = 'none'; } },
    openMenu(btn, proj) {
      const menu = $('projectMenu'); if (!menu) return;
      const active = this.samePath(proj.path, state.workdir);
      const canShell = Platform.has('desktop-shell');
      const items = [];
      if (!active) items.push({ act: 'switch', icon: 'folder', label: '切换到此项目' });
      items.push({ act: 'new', icon: 'plus', label: '新建对话' });
      if (canShell) {
        items.push({ act: 'reveal', icon: 'folder', label: '在文件管理器中显示' });
        items.push({ act: 'terminal', icon: 'terminal', label: '在终端中打开' });
      }
      if (!active) items.push({ act: 'remove', icon: 'trash', label: '从列表移除', danger: true });
      const icons = {
        folder: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>',
        plus: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 5v14M5 12h14"/></svg>',
        terminal: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg>',
        trash: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><polyline points="3 6 5 6 21 6"/><path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/></svg>',
      };
      menu.innerHTML = items.map((it) => `<button class="ws-menu-item ${it.danger ? 'danger' : ''}" type="button" data-proj-menu="${it.act}">${icons[it.icon]}<span>${it.label}</span></button>`).join('');
      menu.classList.add('open');
      menu.style.display = 'flex';
      const r = btn.getBoundingClientRect();
      const mw = 190;
      const left = Math.min(window.innerWidth - mw - 8, Math.max(8, r.right - mw));
      let top = r.bottom + 4;
      if (top + menu.offsetHeight > window.innerHeight - 8) top = Math.max(8, r.top - menu.offsetHeight - 4);
      menu.style.left = left + 'px';
      menu.style.top = top + 'px';
      menu.onclick = async (e) => {
        const item = e.target.closest('[data-proj-menu]'); if (!item) return;
        const act = item.dataset.projMenu;
        this.closeMenu();
        if (act === 'switch') await this.switchTo(proj.path);
        else if (act === 'new') await this.newConversationIn(proj.path);
        else if (act === 'reveal' || act === 'terminal') {
          const res = await HostBridge.call(act === 'terminal' ? 'shell.openTerminal' : 'shell.reveal', { path: proj.path });
          if (res && res.ok) toast(act === 'terminal' ? '已在终端中打开项目' : '已在文件管理器中显示项目', 'success');
        } else if (act === 'remove') {
          try {
            const data = await apiJSON('/api/workspace/remove', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ path: proj.path }) });
            if (!data.ok) { toast(data.error || '移除失败', 'error'); return; }
            this.list = data.projects || [];
            this.render();
            toast('已从项目列表移除', 'success');
          } catch (err) { toast('移除失败: ' + err.message, 'error'); }
        }
      };
    },
    bind() {
      const refresh = $('btnRefreshProjects');
      if (refresh) refresh.addEventListener('click', () => this.load());
      document.addEventListener('click', (e) => {
        const menu = $('projectMenu');
        if (menu && menu.classList.contains('open') && !e.target.closest('#projectMenu') && !e.target.closest('[data-proj-act="more"]')) this.closeMenu();
      });
      window.addEventListener('resize', () => this.closeMenu());
      const list = $('projectList');
      if (list) list.addEventListener('scroll', () => this.closeMenu());
    },
  };

  // 桌面端专属：把当前工作区交给系统文件管理器 / 终端打开
  async function runWorkspaceAction(kind) {
    if (!HostBridge.available) { toast('该操作需要桌面端宿主支持', 'info'); return; }
    const workdir = state.workdir;
    if (!workdir) { toast('尚未选择工作区', 'info'); return; }
    const action = kind === 'terminal' ? 'shell.openTerminal' : 'shell.reveal';
    const res = await HostBridge.call(action, { path: workdir });
    if (res && res.ok) {
      toast(kind === 'terminal' ? '已在终端中打开工作区' : '已在文件管理器中显示工作区', 'success');
    }
  }

  const CmdPalette = {
    filtered: [],
    active: 0,
    opened: false,
    build() {
      const wb = (id, label) => ({ name: '工作台：' + label, hint: 'Workbench', run: () => openWorkbenchTab(id) });
      const view = (id, label) => ({
        name: '左栏：' + label, hint: 'View',
        run: () => { const b = document.querySelector('.act-btn[data-view="' + id + '"]'); if (b) b.click(); },
      });
      return [
        { name: '新建会话', hint: 'Ctrl+K', run: () => triggerNewSessionModal() },
        { name: '切换深 / 浅主题', hint: '外观', run: () => applyTheme(state.theme === 'dark' ? 'light' : 'dark') },
        { name: '权限：只读', hint: 'Read-Only', run: () => setPermissionMode('readonly') },
        { name: '权限：人工审批', hint: 'Ask', run: () => setPermissionMode('ask') },
        { name: '权限：快速模式', hint: 'Fast', run: () => setPermissionMode('fast') },
        { name: '权限：自动放行', hint: 'Auto', run: () => setPermissionMode('auto') },
        { name: '权限：一键放行全部非高危', hint: 'Fast Allow', run: () => grantFastL1() },
        view('sessions', '项目与对话'), view('explorer', '资源管理器'), view('changes', '源码变更'),
        wb('preview', '代码 / Diff'), wb('tools', '工具'), wb('models', '模型配置'), wb('permissions', '权限'),
        wb('metrics', '指标'), wb('config', '知识库与提示词'), wb('extensions', '扩展'),
        wb('tasks', '任务中心'), wb('settings', '设置'),
        { name: '刷新文件树', hint: 'Explorer', run: () => loadFileTree() },
        { name: '刷新 Git 变更', hint: 'Changes', run: () => loadChanges() },
        { name: '刷新运行指标', hint: 'Metrics', run: () => refreshMetrics() },
        { name: '清空插队队列', hint: 'Queue', run: async () => { try { await apiJSON('/api/chat/queue', { method: 'DELETE' }); updateQueueUI(0); } catch {} } },
        { name: '扩展：生成一个新插件方案', hint: '创造模式', run: () => Extensions.createPrompt() },
        { name: '添加附件', hint: Platform.has('native-files') ? '原生选择' : '上传', run: () => pickAttachments() },
        { name: '切换工作区目录', hint: '工作区', run: () => WorkspacePicker.open() },
        { name: '工作区：在文件管理器中显示', hint: '桌面', cap: 'desktop-shell', run: () => runWorkspaceAction('reveal') },
        { name: '工作区：在终端中打开', hint: '桌面', cap: 'desktop-shell', run: () => runWorkspaceAction('terminal') },
        { name: '窗口：最小化', hint: '桌面', cap: 'native-window', run: () => HostBridge.call('window.minimize') },
        { name: '窗口：最大化', hint: '桌面', cap: 'native-window', run: () => HostBridge.call('window.maximize') },
        { name: '关于 枢 / AXIS', hint: '品牌', run: () => toast('枢 / AXIS · 以循环为轴，编排工具、子代理与记忆', 'info') },
      ];
    },
    bind() {
      const input = $('cmdInput');
      input.addEventListener('input', () => { this.active = 0; this.render(); });
      input.addEventListener('keydown', (e) => {
        e.stopPropagation();
        if (e.key === 'ArrowDown') { e.preventDefault(); this.active = Math.min(this.active + 1, this.filtered.length - 1); this.render(); }
        else if (e.key === 'ArrowUp') { e.preventDefault(); this.active = Math.max(this.active - 1, 0); this.render(); }
        else if (e.key === 'Enter') { e.preventDefault(); this.exec(this.active); }
        else if (e.key === 'Escape') { e.preventDefault(); this.close(); }
      });
      $('commandPalette').addEventListener('click', (e) => { if (e.target.id === 'commandPalette') this.close(); });
    },
    toggle() { this.opened ? this.close() : this.show(); },
    show() {
      const box = $('commandPalette');
      box.hidden = false; this.opened = true; this.active = 0;
      $('cmdInput').value = ''; this.render();
      setTimeout(() => $('cmdInput').focus(), 20);
    },
    close() { $('commandPalette').hidden = true; this.opened = false; },
    render() {
      const q = ($('cmdInput').value || '').trim().toLowerCase();
      this.filtered = this.build().filter((c) => !q || (c.name + ' ' + (c.hint || '')).toLowerCase().includes(q));
      if (this.active >= this.filtered.length) this.active = Math.max(0, this.filtered.length - 1);
      const list = $('cmdList');
      list.innerHTML = this.filtered.length
        ? this.filtered.map((c, i) => {
            const off = c.cap && !Platform.has(c.cap);
            return `<div class="cmd-item ${i === this.active ? 'active' : ''} ${off ? 'off' : ''}" data-idx="${i}"><span class="cmd-name">${escapeHtml(c.name)}</span><span class="cmd-hint">${escapeHtml(off ? '需桌面端' : (c.hint || ''))}</span></div>`;
          }).join('')
        : '<div class="cmd-empty">没有匹配的命令</div>';
      $('cmdCount').textContent = this.filtered.length + ' 条';
      list.onclick = (e) => { const row = e.target.closest('.cmd-item'); if (row) this.exec(Number(row.dataset.idx)); };
    },
    exec(idx) {
      const c = this.filtered[idx]; if (!c) return;
      this.close();
      if (c.cap && !Platform.has(c.cap)) { toast('该命令需要桌面端宿主支持（阶段 4 桥接后可用）', 'info'); return; }
      try { c.run(); TaskCenter.record(c.name); }
      catch (e) { toast('命令执行失败：' + e.message, 'error'); }
    },
  };

  const Extensions = {
    tools: [],
    hidden: JSON.parse(localStorage.getItem('axis_ext_hidden') || '[]'),
    async render() {
      const el = $('wb-extensions'); if (!el) return;
      try { const d = await apiJSON('/api/tools'); this.tools = d.tools || []; } catch {}
      const cards = this.tools.length
        ? this.tools.map((t) => {
            const src = /^mcp[_.]/i.test(t.name) ? 'MCP' : /^(sub_?agent|agent_|spawn)/i.test(t.name) ? '子代理' : '内置';
            const off = this.hidden.includes(t.name);
            return `<div class="ext-card ${off ? 'off' : ''}">
              <div class="ext-head"><span class="ext-name">${escapeHtml(t.name)}</span><span class="ext-src">${src}</span>
              <button class="ext-toggle" data-ext="${escapeHtml(t.name)}" type="button">${off ? '显示' : '隐藏'}</button></div>
              <div class="ext-desc">${escapeHtml(t.description || '')}</div></div>`;
          }).join('')
        : '<div class="pane-sub">暂无已注册工具</div>';
      el.innerHTML = `
        <div class="pane-toolbar"><div><div class="section-title">扩展与插件</div><div class="pane-sub">能力即插件 · 开关仅影响本地视图</div></div>
          <button class="ghost-btn" id="btnRefreshExt" type="button">刷新</button></div>
        <div class="ext-create">
          <div class="ext-create-title">创造模式</div>
          <div class="pane-sub">像聊天一样描述你想要的插件，让 AXIS 给出实现方案</div>
          <button class="primary-btn" id="btnCreateExt" type="button">生成扩展方案</button>
        </div>
        <div class="ext-grid">${cards}</div>`;
      el.onclick = (e) => {
        if (e.target.id === 'btnRefreshExt') { this.render(); return; }
        if (e.target.id === 'btnCreateExt') { this.createPrompt(); return; }
        const btn = e.target.closest('.ext-toggle');
        if (btn) {
          const n = btn.dataset.ext;
          this.hidden = this.hidden.includes(n) ? this.hidden.filter((x) => x !== n) : this.hidden.concat(n);
          localStorage.setItem('axis_ext_hidden', JSON.stringify(this.hidden));
          this.render();
        }
      };
    },
    createPrompt() {
      $('inputBox').value = '';
      insertAtInput('请基于现有 tool.Tool 接口，帮我设计一个新的内置插件：说明用途、入参 JSON schema、执行逻辑、风险等级，以及需要写进 tools_config.json 的配置项。');
      $('inputBox').focus();
      toast('已填入创造模式提示词，可修改后发送', 'success');
    },
  };

  const TaskCenter = {
    history: JSON.parse(localStorage.getItem('axis_task_history') || '[]'),
    approvals: JSON.parse(localStorage.getItem('axis_approvals') || '[]'),
    record(name) {
      this.history.unshift({ name, at: new Date().toLocaleTimeString('zh-CN', { hour12: false }) });
      this.history = this.history.slice(0, 12);
      localStorage.setItem('axis_task_history', JSON.stringify(this.history));
    },
    recordApproval(id, approved, always, reason) {
      const tool = ($('confirmToolName') && $('confirmToolName').textContent) || '未命名工具';
      this.approvals.unshift({ tool, approved, always, reason, at: new Date().toLocaleTimeString('zh-CN', { hour12: false }) });
      this.approvals = this.approvals.slice(0, 12);
      localStorage.setItem('axis_approvals', JSON.stringify(this.approvals));
    },
    currentSteps() {
      const box = $('liveStepsList'); if (!box) return [];
      return Array.from(box.querySelectorAll('.live-step-row') || []).map((r) => ({ text: (r.textContent || '').trim(), state: r.className || '' }));
    },
    render() {
      const el = $('wb-tasks'); if (!el) return;
      const steps = this.currentSteps();
      const stepHtml = steps.length
        ? steps.map((s) => `<div class="task-row ${s.state.includes('done') ? 'done' : ''}"><span class="task-dot"></span><span>${escapeHtml(s.text)}</span></div>`).join('')
        : '<div class="pane-sub">当前没有进行中的任务步骤</div>';
      const histHtml = this.history.length
        ? this.history.map((h) => `<div class="task-row"><span class="task-time">${escapeHtml(h.at)}</span><span>${escapeHtml(h.name)}</span></div>`).join('')
        : '<div class="pane-sub">暂无命令记录</div>';
      const apprHtml = this.approvals.length
        ? this.approvals.map((a) => `<div class="task-row"><span class="task-time">${escapeHtml(a.at)}</span><span>${escapeHtml(a.tool)} · ${a.approved ? (a.always ? '本会话放行' : '允许本次') : '已拒绝'}${a.reason ? ' · ' + escapeHtml(a.reason) : ''}</span></div>`).join('')
        : '<div class="pane-sub">暂无审批记录</div>';
      el.innerHTML = `
        <div class="task-block"><div class="section-title">当前任务进度</div><div class="task-list">${stepHtml}</div></div>
        <div class="task-block"><div class="section-title">本地命令历史</div><div class="task-list">${histHtml}</div>
          <div class="pane-sub">命令面板执行记录保存在浏览器本地</div></div>
        <div class="task-block"><div class="section-title">审批复核</div><div class="task-list">${apprHtml}</div></div>`;
    },
  };

  const Settings = {
    stored() { try { return JSON.parse(localStorage.getItem('axis_settings') || '{}'); } catch { return {}; } },
    save(patch) { const s = Object.assign(this.stored(), patch); localStorage.setItem('axis_settings', JSON.stringify(s)); this.applyStored(s); this.render(); return s; },
    applyStored(s) {
      const cfg = s || this.stored();
      document.documentElement.style.setProperty('--ui-scale', String(cfg.scale || 1));
      document.documentElement.dataset.reduceMotion = cfg.reduceMotion ? '1' : '0';
      if (cfg.defaultPerm && state.permissionMode !== cfg.defaultPerm) {
        apiJSON('/api/permissions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ mode: cfg.defaultPerm }) })
          .then((res) => { state.permissionMode = res.mode; renderPermissionUI(); }).catch(() => {});
      }
    },
    render() {
      const el = $('wb-settings'); if (!el) return;
      const cfg = this.stored();
      const scale = Number(cfg.scale || 1);
      const seg = (key, val, label) => {
        const cur = key === 'defaultPerm' ? (cfg.defaultPerm || state.permissionMode) : cfg[key];
        return `<button class="seg-btn ${String(cur) === String(val) ? 'active' : ''}" data-set="${key}" data-val="${val}" type="button">${label}</button>`;
      };
      const scaleSeg = (v, label) => `<button class="seg-btn ${scale === v ? 'active' : ''}" data-set="scale" data-val="${v}" type="button">${label}</button>`;
      const hostOk = HostBridge.available;
      el.innerHTML = `
        <div class="settings-group"><div class="section-title">外观</div>
          <div class="settings-row"><span>主题</span><div class="seg">
            <button class="seg-btn ${state.theme === 'dark' ? 'active' : ''}" data-theme-set="dark" type="button">深色</button>
            <button class="seg-btn ${state.theme === 'light' ? 'active' : ''}" data-theme-set="light" type="button">浅色</button></div></div>
          <div class="settings-row"><span>界面字号</span><div class="seg">${scaleSeg(0.9, '小')}${scaleSeg(1, '标准')}${scaleSeg(1.15, '大')}</div></div>
          <div class="settings-row"><span>减少动效</span><button class="switch ${cfg.reduceMotion ? 'on' : ''}" data-set="reduceMotion" data-val="${cfg.reduceMotion ? '0' : '1'}" type="button"><span></span></button></div>
        </div>
        <div class="settings-group"><div class="section-title">执行</div>
          <div class="settings-row"><span>默认权限模式</span><div class="seg">${seg('defaultPerm', 'readonly', '只读')}${seg('defaultPerm', 'ask', '审批')}${seg('defaultPerm', 'fast', '快速')}${seg('defaultPerm', 'auto', '自动')}</div></div>
        </div>
        <div class="settings-group"><div class="section-title">快捷键</div>
          <div class="kbd-table"><div><span>命令面板</span><span class="kbd">Ctrl+Shift+P</span></div>
            <div><span>新建会话</span><span class="kbd">Ctrl+K</span></div>
            <div><span>切换左栏</span><span class="kbd">Ctrl+B</span></div>
            <div><span>发送</span><span class="kbd">Enter</span></div>
            <div><span>引用文件 / 指令</span><span class="kbd">@ / /</span></div></div>
        </div>
        <div class="settings-group"><div class="section-title">桌面增强</div>
          <div class="host-list">
            <div><span>无边框窗口与窗控</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已启用' : '仅桌面端'}</span></div>
            <div><span>原生文件选择（附件）</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已启用' : '仅桌面端'}</span></div>
            <div><span>文件管理器 / 终端集成</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已启用' : '仅桌面端'}</span></div>
            <div><span>系统托盘与关闭最小化</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已启用' : '仅桌面端'}</span></div>
            <div><span>记住上次工作区与窗口尺寸</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已启用' : '仅桌面端'}</span></div>
          </div>
          <div class="pane-sub">Web 端保持轻量沙箱模式；以上能力仅在桌面 App 中由 Wails 宿主提供，Web 端自动隐藏相关入口。</div>
        </div>`;
      el.onclick = (e) => {
        const b = e.target.closest('button'); if (!b) return;
        if (b.dataset.themeSet) { applyTheme(b.dataset.themeSet); this.render(); return; }
        if (!b.dataset.set) return;
        let val = b.dataset.val;
        if (b.dataset.set === 'scale') val = Number(val);
        else if (b.dataset.set === 'reduceMotion') val = val === '1';
        this.save({ [b.dataset.set]: val });
        if (b.dataset.set === 'defaultPerm') setPermissionMode(String(val));
      };
    },
  };

  const SessionTabs = {
    tabs: JSON.parse(localStorage.getItem('axis_tabs') || '[]'),
    render() {
      const el = $('sessionTabs'); if (!el) return;
      if (state.currentSessionId && !this.tabs.includes(state.currentSessionId)) {
        this.tabs.unshift(state.currentSessionId);
        this.tabs = this.tabs.slice(0, 5);
        localStorage.setItem('axis_tabs', JSON.stringify(this.tabs));
      }
      const visible = this.tabs.filter((id) => state.sessions.some((s) => s.id === id));
      el.innerHTML = visible.length
        ? visible.map((id) => {
            const s = state.sessions.find((x) => x.id === id) || {};
            return `<button class="session-tab ${id === state.currentSessionId ? 'active' : ''}" data-session="${escapeHtml(id)}" type="button">${escapeHtml(s.title || id)}</button>`;
          }).join('')
        : '<span class="tab-empty">会话标签将在切换会话后出现</span>';
      el.onclick = (e) => { const b = e.target.closest('.session-tab'); if (b) switchSession(b.dataset.session); };
    },
  };

  const DragDrop = {
    depth: 0,
    bind() {
      const ov = $('dropOverlay');
      const hasFiles = (e) => e.dataTransfer && Array.from(e.dataTransfer.types || []).includes('Files');
      window.addEventListener('dragenter', (e) => { if (!hasFiles(e)) return; this.depth++; ov.hidden = false; });
      window.addEventListener('dragleave', () => { this.depth = Math.max(0, this.depth - 1); if (!this.depth) ov.hidden = true; });
      window.addEventListener('dragover', (e) => { if (hasFiles(e)) e.preventDefault(); });
      window.addEventListener('drop', async (e) => {
        e.preventDefault(); this.depth = 0; ov.hidden = true;
        const files = Array.from((e.dataTransfer && e.dataTransfer.files) || []);
        if (files.length) await uploadFiles(files);
      });
    },
  };

  applyTheme(state.theme);
  renderPermissionUI();
  Settings.applyStored();
  Platform.init('web');
  CmdPalette.bind();
  DragDrop.bind();
  HostBridge.bind();
  WorkspacePicker.bind();
  Projects.bind();
  SessionTabs.render();
  Promise.all([loadMeta(), loadTools(), loadSessions(), Projects.load(), loadWorkspaceFiles(), loadChanges()]).then(async () => {
    // 元数据已确定 mode，此时探测原生桥；成功则重算能力表点亮 App 专属入口。
    await HostBridge.probe();
    if (state.currentSessionId) loadSessionMessages(state.currentSessionId);
  });
})();
