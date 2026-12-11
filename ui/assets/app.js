(() => {
  const $ = (id) => document.getElementById(id);

  const state = {
    sessions: [],
    currentSessionId: null,
    attachments: [],
    busy: false,
    abortCtrl: null,
    pendingDeleteId: null,
    pendingConfirmId: null,
    theme: localStorage.getItem('goagent_theme') || 'dark',
    autoScroll: true,
    userTurnCount: 0,
    queuedCount: 0,
    models: [],
    currentModel: '',
    permissionMode: 'ask',
    riskyTools: [],
    sessionAllowed: [],
  };

  function applyTheme(theme) {
    state.theme = theme;
    document.documentElement.setAttribute('data-theme', theme);
    localStorage.setItem('goagent_theme', theme);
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
    }, 2500);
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
      const safeLang = escapeHtml(lang || 'text');
      const highlighted = highlightCode(code.replace(/\n$/, ''), lang);
      codeBlocks.push(
        `<pre><div class="code-head"><span>${safeLang}</span><button class="code-copy" type="button">复制</button></div><code>${highlighted}</code></pre>`
      );
      return `\u0000CODEBLOCK_${idx}\u0000`;
    });

    const lines = text.split('\n');
    const out = [];
    let inUl = false, inOl = false, inTable = false;

    const closeLists = () => {
      if (inUl) { out.push('</ul>'); inUl = false; }
      if (inOl) { out.push('</ol>'); inOl = false; }
    };
    const closeTable = () => {
      if (inTable) { out.push('</tbody></table>'); inTable = false; }
    };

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
      if (cbMatch) {
        closeLists(); closeTable();
        out.push(codeBlocks[Number(cbMatch[1])]);
        continue;
      }
      if (line.trim().startsWith('|') && line.trim().endsWith('|')) {
        closeLists();
        const cells = line.trim().slice(1, -1).split('|').map((c) => c.trim());
        const nextLine = (lines[i + 1] || '').trim();
        if (!inTable && /^\|?[\s:-]+\|/.test(nextLine)) {
          out.push('<table><thead><tr>' + cells.map((c) => `<th>${inlineFormat(c)}</th>`).join('') + '</tr></thead><tbody>');
          inTable = true;
          i++;
          continue;
        }
        if (inTable) {
          out.push('<tr>' + cells.map((c) => `<td>${inlineFormat(c)}</td>`).join('') + '</tr>');
          continue;
        }
      } else {
        closeTable();
      }
      const hMatch = line.match(/^(#{1,3})\s+(.+)$/);
      if (hMatch) { closeLists(); out.push(`<h${hMatch[1].length}>${inlineFormat(hMatch[2])}</h${hMatch[1].length}>`); continue; }
      if (line.startsWith('> ')) { closeLists(); out.push(`<blockquote>${inlineFormat(line.slice(2))}</blockquote>`); continue; }
      const ulMatch = line.match(/^\s*[-*]\s+(.+)$/);
      if (ulMatch) {
        if (inOl) { out.push('</ol>'); inOl = false; }
        if (!inUl) { out.push('<ul>'); inUl = true; }
        out.push(`<li>${inlineFormat(ulMatch[1])}</li>`);
        continue;
      }
      const olMatch = line.match(/^\s*\d+\.\s+(.+)$/);
      if (olMatch) {
        if (inUl) { out.push('</ul>'); inUl = false; }
        if (!inOl) { out.push('<ol>'); inOl = true; }
        out.push(`<li>${inlineFormat(olMatch[1])}</li>`);
        continue;
      }
      closeLists();
      if (line.trim() === '') continue;
      out.push(`<p>${inlineFormat(line)}</p>`);
    }
    closeLists();
    closeTable();
    return out.join('').replace(/\u0000CODEBLOCK_(\d+)\u0000/g, (_, idx) => codeBlocks[Number(idx)]);
  }

  // 智能滚动
  const chatScroll = $('chatScroll');
  function isNearBottom() {
    return chatScroll.scrollHeight - chatScroll.scrollTop - chatScroll.clientHeight < 90;
  }
  function maybeScrollToBottom(force = false) {
    if (force || state.autoScroll) chatScroll.scrollTop = chatScroll.scrollHeight;
  }
  chatScroll.addEventListener('scroll', () => {
    const near = isNearBottom();
    state.autoScroll = near;
    $('btnScrollBottom').hidden = near;
  });
  $('btnScrollBottom').addEventListener('click', () => {
    state.autoScroll = true;
    chatScroll.scrollTo({ top: chatScroll.scrollHeight, behavior: 'smooth' });
  });

  // 60fps 自适应平滑吐字引擎
  function createSmoothStreamer(onRender, onDone) {
    let pending = '', displayed = '', rafId = null, streamEnded = false, finished = false;
    const tick = () => {
      rafId = null;
      if (pending.length > 0) {
        const step = streamEnded
          ? Math.max(4, Math.ceil(pending.length / 4))
          : Math.max(1, Math.min(24, Math.ceil(pending.length / 7)));
        displayed += pending.slice(0, step);
        pending = pending.slice(step);
        onRender(displayed, true);
      }
      if (pending.length > 0) {
        rafId = requestAnimationFrame(tick);
      } else if (streamEnded && !finished) {
        finished = true;
        onRender(displayed, false);
        if (onDone) onDone(displayed);
      }
    };
    return {
      push(chunk) {
        if (!chunk) return;
        pending += chunk;
        if (!rafId) rafId = requestAnimationFrame(tick);
      },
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
        if (!finished) {
          finished = true;
          displayed += pending;
          pending = '';
          onRender(displayed, false);
          if (onDone) onDone(displayed);
        }
      },
    };
  }

  function hideWelcome() { const w = $('welcomeScreen'); if (w) w.style.display = 'none'; }
  function showWelcome() { const w = $('welcomeScreen'); if (w) w.style.display = ''; }
  function clearChatMessages() {
    const container = $('chatContainer');
    Array.from(container.children).forEach((c) => { if (c.id !== 'welcomeScreen') c.remove(); });
    state.userTurnCount = 0;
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
    row.dataset.turnIndex = String(turnIdx);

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
      <button class="msg-act-btn act-rewind" type="button" title="回退到此消息并重新编辑">回退并编辑</button>
      <button class="msg-act-btn act-copy-user" type="button">复制</button>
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
    if (state.busy) {
      toast('请先停止当前运行再回退节点', 'error');
      return;
    }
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
      toast('已回退到该检查点，可修改后重新发送', 'success');
    } catch (e) {
      toast('回退失败: ' + e.message, 'error');
    }
  }

  function renderHistoryMessages(msgs) {
    clearChatMessages();
    msgs.forEach((m) => {
      if (m.role === 'user') {
        appendUserMessage(m.content || '', m.attachments || [], m.turn_index);
      } else if (m.role === 'assistant' && m.content) {
        const turn = createAssistantTurn();
        turn.setStaticText(m.content);
      }
    });
  }

  function createAssistantTurn(promptForRetry = '') {
    hideWelcome();
    const row = document.createElement('div');
    row.className = 'msg-row assistant';

    // Antigravity 步骤折叠时间线
    const timeline = document.createElement('div');
    timeline.className = 'step-timeline';
    timeline.hidden = true;
    timeline.innerHTML = `
      <div class="step-summary">
        <div class="step-summary-ind"><span class="spinner"></span></div>
        <span class="step-summary-text">执行步骤…</span>
        <svg class="step-chevron" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="9 18 15 12 9 6"/></svg>
      </div>
      <div class="step-list"></div>
    `;
    timeline.querySelector('.step-summary').addEventListener('click', () => timeline.classList.toggle('open'));
    row.appendChild(timeline);

    const bubble = document.createElement('div');
    bubble.className = 'msg-bubble md streaming-cursor';
    row.appendChild(bubble);

    const actions = document.createElement('div');
    actions.className = 'msg-actions';
    actions.hidden = true;
    actions.innerHTML = `
      <button class="msg-act-btn act-copy" type="button">复制</button>
      ${promptForRetry ? '<button class="msg-act-btn act-retry" type="button">重新生成</button>' : ''}
    `;
    row.appendChild(actions);

    $('chatContainer').appendChild(row);
    maybeScrollToBottom();

    const stepMap = new Map();
    let rawText = '';
    let hasError = false;
    const turnStart = performance.now();

    const updateTimelineSummary = () => {
      const items = Array.from(stepMap.values());
      if (items.length === 0) return;
      timeline.hidden = false;
      const running = items.find((it) => it.phase === 'start' || it.phase === 'confirm');
      const hasErr = items.some((it) => it.phase === 'error' || it.phase === 'denied');
      const ind = timeline.querySelector('.step-summary-ind');
      const txt = timeline.querySelector('.step-summary-text');
      if (running) {
        ind.innerHTML = '<span class="spinner"></span>';
        txt.textContent = `正在执行 ${running.name}… (${items.length} 步)`;
      } else {
        const totalMs = Math.max(1, Math.round(performance.now() - turnStart));
        ind.innerHTML = `<span class="tool-dot ${hasErr ? 'error' : ''}"></span>`;
        txt.textContent = `已执行 ${items.length} 个步骤 · ${totalMs} ms`;
      }
    };

    const streamer = createSmoothStreamer(
      (displayed, isStreaming) => {
        if (hasError) return;
        rawText = displayed;
        if (displayed) bubble.innerHTML = renderMarkdown(displayed, isStreaming);
        maybeScrollToBottom();
      },
      () => {
        bubble.classList.remove('streaming-cursor');
        if (!rawText && stepMap.size === 0 && !hasError) {
          row.remove();
          return;
        }
        if (rawText && !hasError) actions.hidden = false;
      }
    );

    actions.querySelector('.act-copy').addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(rawText); toast('已复制回复', 'success'); } catch {}
    });
    const retryBtn = actions.querySelector('.act-retry');
    if (retryBtn) {
      retryBtn.addEventListener('click', () => {
        if (!state.busy && promptForRetry) sendMessage(promptForRetry);
      });
    }

    return {
      pushChunk(chunk) { streamer.push(chunk); },
      setStaticText(full) {
        rawText = full || '';
        bubble.classList.remove('streaming-cursor');
        bubble.innerHTML = renderMarkdown(rawText, false);
        if (rawText) actions.hidden = false;
        maybeScrollToBottom();
      },
      setError(msg) {
        hasError = true;
        streamer.abort();
        row.className = 'msg-row error';
        bubble.classList.remove('md', 'streaming-cursor');
        bubble.textContent = msg;
        actions.hidden = true;
        maybeScrollToBottom(true);
      },
      finish() { streamer.end(); },
      abort() { streamer.abort(); },
      upsertTool(evt) {
        const key = evt.id || evt.name;
        let entry = stepMap.get(key);
        if (!entry) {
          const item = document.createElement('div');
          item.className = 'step-item';
          item.innerHTML = `
            <div class="step-item-head">
              <div class="step-ind"><span class="spinner"></span></div>
              <span class="tool-name"></span>
              <span class="step-dur"></span>
            </div>
            <div class="step-item-body"></div>
          `;
          item.querySelector('.step-item-head').addEventListener('click', () => item.classList.toggle('open'));
          timeline.querySelector('.step-list').appendChild(item);
          entry = { item, name: evt.name || 'tool', phase: 'start', startedAt: performance.now() };
          stepMap.set(key, entry);
        }
        entry.phase = evt.phase || 'start';
        const ind = entry.item.querySelector('.step-ind');
        if (entry.phase === 'start' || entry.phase === 'confirm') {
          ind.innerHTML = '<span class="spinner"></span>';
        } else {
          ind.innerHTML = `<span class="tool-dot ${entry.phase === 'done' ? '' : entry.phase}"></span>`;
        }
        entry.item.querySelector('.tool-name').textContent = entry.name;
        const durMap = {
          start: '执行中',
          confirm: '待审批',
          denied: '已拒绝',
          done: `${Math.max(1, Math.round(performance.now() - entry.startedAt))} ms`,
          error: '失败',
        };
        entry.item.querySelector('.step-dur').textContent = durMap[entry.phase] || entry.phase;

        const parts = [];
        if (evt.arguments) parts.push('参数:\n' + formatMaybeJSON(evt.arguments));
        if (evt.detail) parts.push('输出:\n' + evt.detail);
        entry.item.querySelector('.step-item-body').textContent = parts.join('\n\n');
        updateTimelineSummary();
        maybeScrollToBottom();
      },
    };
  }

  function formatMaybeJSON(s) {
    try { return JSON.stringify(JSON.parse(s), null, 2); } catch { return s; }
  }

  $('chatContainer').addEventListener('click', async (e) => {
    const btn = e.target.closest('.code-copy');
    if (!btn) return;
    const code = btn.closest('pre')?.querySelector('code');
    if (!code) return;
    try {
      await navigator.clipboard.writeText(code.textContent || '');
      const old = btn.textContent;
      btn.textContent = '已复制';
      setTimeout(() => { btn.textContent = old; }, 1400);
    } catch {}
  });

  // Drawer & Modals
  function openDrawer(tabName = 'tools') {
    $('drawerBackdrop').hidden = false;
    $('inspectorDrawer').classList.add('open');
    $('inspectorDrawer').setAttribute('aria-hidden', 'false');
    switchDrawerTab(tabName);
  }
  function closeDrawer() {
    $('drawerBackdrop').hidden = true;
    $('inspectorDrawer').classList.remove('open');
    $('inspectorDrawer').setAttribute('aria-hidden', 'true');
  }
  function switchDrawerTab(tabName) {
    document.querySelectorAll('.drawer-tab').forEach((t) => t.classList.toggle('active', t.getAttribute('data-tab') === tabName));
    document.querySelectorAll('.drawer-pane').forEach((p) => p.classList.toggle('active', p.id === `pane-${tabName}`));
    if (tabName === 'tools') loadTools();
    if (tabName === 'permissions') renderPermissionsPane();
    if (tabName === 'metrics') refreshMetrics();
    if (tabName === 'rag') loadRagDir();
    if (tabName === 'prompt') loadPrompt();
  }

  document.querySelectorAll('[data-drawer-tab]').forEach((btn) => {
    btn.addEventListener('click', () => openDrawer(btn.getAttribute('data-drawer-tab')));
  });
  document.querySelectorAll('.drawer-tab').forEach((btn) => {
    btn.addEventListener('click', () => switchDrawerTab(btn.getAttribute('data-tab')));
  });
  $('btnOpenInspector').addEventListener('click', () => openDrawer('rag'));
  $('btnCloseDrawer').addEventListener('click', closeDrawer);
  $('drawerBackdrop').addEventListener('click', closeDrawer);

  function openModal(id) { $(id).hidden = false; }
  function closeModal(id) { $(id).hidden = true; }
  document.querySelectorAll('[data-close]').forEach((btn) => {
    btn.addEventListener('click', () => closeModal(btn.getAttribute('data-close')));
  });

  async function apiJSON(url, opts = {}) {
    const res = await fetch(url, opts);
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    return data;
  }

  function updateContextPill(tokens, maxTokens = 24000) {
    const pct = Math.min(100, Math.round((tokens / Math.max(1, maxTokens)) * 100));
    $('ctxFill').style.width = `${pct}%`;
    const fmt = (n) => (n >= 1000 ? `${(n / 1000).toFixed(1)}k` : String(n));
    $('ctxText').textContent = `${fmt(tokens)} / ${fmt(maxTokens)}`;
  }

  function renderPermissionUI() {
    document.querySelectorAll('.perm-opt').forEach((b) => {
      b.classList.toggle('active', b.getAttribute('data-perm') === state.permissionMode);
    });
    document.querySelectorAll('#drawerPermCards .perm-card').forEach((c) => {
      c.classList.toggle('active', c.getAttribute('data-perm') === state.permissionMode);
    });
  }

  function renderPermissionsPane() {
    renderPermissionUI();
    $('allowlistBox').innerHTML = state.sessionAllowed.length
      ? state.sessionAllowed.map((n) => `<span class="tag-chip">${escapeHtml(n)}</span>`).join('')
      : '<span class="form-hint">暂无免审批工具</span>';
    $('riskyToolsBox').innerHTML = state.riskyTools
      .map((n) => `<span class="tag-chip">${escapeHtml(n)}</span>`)
      .join('');
  }

  async function setPermissionMode(mode) {
    try {
      const res = await apiJSON('/api/permissions', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ mode }),
      });
      state.permissionMode = res.mode;
      state.sessionAllowed = res.session_allowed || [];
      renderPermissionsPane();
      const names = { readonly: '只读模式', ask: '人工审批模式', auto: '自动放行模式' };
      toast(`已切换为：${names[mode] || mode}`, 'success');
    } catch (e) {
      toast('切换权限失败: ' + e.message, 'error');
    }
  }

  document.querySelectorAll('.perm-opt, #drawerPermCards .perm-card').forEach((btn) => {
    btn.addEventListener('click', () => setPermissionMode(btn.getAttribute('data-perm')));
  });

  $('btnClearAllowlist').addEventListener('click', async () => {
    try {
      const res = await apiJSON('/api/permissions', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ clear_session_allowed: true }),
      });
      state.sessionAllowed = res.session_allowed || [];
      renderPermissionsPane();
      toast('已重置会话白名单', 'success');
    } catch (e) {
      toast('重置失败: ' + e.message, 'error');
    }
  });

  // Model Picker Popover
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
      const data = await apiJSON('/api/models', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ model: m }),
      });
      state.currentModel = data.current;
      state.models = data.models || [];
      renderModelList();
      $('modelPopover').hidden = true;
      toast(`已切换模型：${data.current}`, 'success');
    } catch (e) {
      toast('切换模型失败: ' + e.message, 'error');
    }
  }

  $('btnModelPicker').addEventListener('click', (e) => {
    e.stopPropagation();
    $('modelPopover').hidden = !$('modelPopover').hidden;
  });
  $('modelPopover').addEventListener('click', (e) => e.stopPropagation());
  document.addEventListener('click', () => { $('modelPopover').hidden = true; });
  $('customModelInput').addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      switchModel($('customModelInput').value);
      $('customModelInput').value = '';
    }
  });

  async function loadMeta() {
    try {
      const meta = await apiJSON('/api/meta');
      $('modeBadge').textContent = meta.mode === 'desktop' ? 'Desktop' : 'Web';
      state.currentModel = meta.model || '';
      state.models = meta.models || [];
      state.permissionMode = meta.permission_mode || 'ask';
      state.riskyTools = meta.risky_tools || [];
      state.sessionAllowed = meta.session_allowed || [];
      renderModelList();
      renderPermissionUI();
      updateRagBadge(meta.rag);
      updateMetricsBadge(meta.metrics);
      updateContextPill(meta.context_tokens || 0, meta.max_context_tokens || 24000);
    } catch {}
  }

  function updateRagBadge(rag) {
    if (!rag) return;
    const dot = $('ragDot');
    const txt = $('ragText');
    if (rag.enable) {
      dot.classList.remove('off');
      txt.textContent = `RAG · ${rag.chunks} 片段`;
    } else {
      dot.classList.add('off');
      txt.textContent = 'RAG 关闭';
    }
  }

  function updateMetricsBadge(m) {
    if (!m) return;
    $('tokenCountMini').textContent = m.total_tokens ? String(m.total_tokens) : '0';
  }

  async function loadTools() {
    try {
      const data = await apiJSON('/api/tools');
      const tools = data.tools || [];
      $('toolCount').textContent = String(tools.length);
      $('pane-tools').innerHTML = tools.length
        ? tools.map((t) => `<div class="tool-list-item"><div class="tool-list-name">${escapeHtml(t.name)}</div><div class="tool-list-desc">${escapeHtml(t.description)}</div></div>`).join('')
        : '<p class="modal-desc">暂无已注册工具</p>';
    } catch {}
  }

  async function refreshMetrics() {
    try {
      const m = await apiJSON('/api/metrics');
      updateMetricsBadge(m);
      const rows = Object.entries(m.tools || {}).map(([name, st]) => {
        const rate = st.calls > 0 ? Math.round((st.success / st.calls) * 100) : 100;
        return `<div class="tool-list-item"><div class="tool-list-name">${escapeHtml(name)}</div><div class="tool-list-desc">调用 ${st.calls} · 成功率 ${rate}% · 平均 ${Math.round(st.avg_duration_ms)} ms</div></div>`;
      }).join('') || '<p class="form-hint">暂无工具调用记录</p>';

      $('metricsContent').innerHTML = `
        <div class="metrics-grid">
          <div class="metric-box"><div class="metric-label">总请求</div><div class="metric-val">${m.total_requests}</div></div>
          <div class="metric-box"><div class="metric-label">失败数</div><div class="metric-val">${m.failed_requests}</div></div>
          <div class="metric-box"><div class="metric-label">平均延迟</div><div class="metric-val">${Math.round(m.avg_latency_ms || 0)} ms</div></div>
          <div class="metric-box"><div class="metric-label">Total Tokens</div><div class="metric-val">${m.total_tokens}</div></div>
        </div>
        <div class="sidebar-label" style="padding:6px 0;">工具统计</div>
        ${rows}
      `;
    } catch {}
  }
  $('btnRefreshMetrics').addEventListener('click', refreshMetrics);

  async function loadRagDir() {
    try {
      const st = await apiJSON('/api/rag/status');
      $('ragDirInput').value = st.dir || '';
    } catch {}
  }
  $('confirmRagSave').addEventListener('click', async () => {
    const btn = $('confirmRagSave');
    btn.disabled = true; btn.textContent = '索引中…';
    try {
      const st = await apiJSON('/api/rag/dir', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ dir: $('ragDirInput').value.trim() }),
      });
      updateRagBadge(st);
      await loadTools();
      toast(`知识库索引完成（${st.chunks || 0} 片段）`, 'success');
    } catch (e) {
      toast('知识库加载失败: ' + e.message, 'error');
    } finally {
      btn.disabled = false; btn.textContent = '保存并重建索引';
    }
  });

  async function loadPrompt() {
    try {
      const data = await apiJSON('/api/prompt');
      $('promptTextarea').value = data.prompt || '';
    } catch {}
  }
  $('confirmPromptSave').addEventListener('click', async () => {
    try {
      await apiJSON('/api/prompt', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ prompt: $('promptTextarea').value }),
      });
      toast('系统提示词已更新', 'success');
    } catch (e) {
      toast('保存失败: ' + e.message, 'error');
    }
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

  function renderSessions() {
    const list = $('sessionList');
    list.innerHTML = '';
    const active = state.sessions.find((s) => s.id === state.currentSessionId);
    $('currentSessionTitle').textContent = active ? active.title : '默认会话';
    state.sessions.forEach((s) => {
      const item = document.createElement('div');
      item.className = 'session-item' + (s.id === state.currentSessionId ? ' active' : '');
      item.innerHTML = `
        <div class="session-info">
          <div class="session-title">${escapeHtml(s.title)}</div>
          <div class="session-sub">${escapeHtml(s.updated_at || '')}</div>
        </div>
        <button class="session-del" type="button" title="删除会话">
          <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M18 6L6 18M6 6l12 12"/></svg>
        </button>
      `;
      item.addEventListener('click', (e) => {
        if (!e.target.closest('.session-del')) switchSession(s.id);
      });
      item.querySelector('.session-del').addEventListener('click', (e) => {
        e.stopPropagation();
        state.pendingDeleteId = s.id;
        $('deleteModalDesc').textContent = `确定要删除会话「${s.title}」吗？此操作无法撤销。`;
        openModal('deleteModal');
      });
      list.appendChild(item);
    });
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
    try {
      await apiJSON('/api/sessions/switch', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id }),
      });
      state.currentSessionId = id;
      renderSessions();
      await loadSessionMessages(id);
    } catch (e) {
      toast('切换会话失败: ' + e.message, 'error');
    }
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
      const data = await apiJSON('/api/sessions', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ title }),
      });
      closeModal('newSessionModal');
      state.currentSessionId = data.id;
      clearChatMessages();
      updateContextPill(0);
      await loadSessions();
    } catch (e) {
      toast('新建会话失败: ' + e.message, 'error');
    }
  });
  $('newSessionTitleInput').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('confirmNewSession').click(); });

  $('confirmDeleteSession').addEventListener('click', async () => {
    const id = state.pendingDeleteId;
    if (!id) return;
    try {
      await apiJSON('/api/sessions', {
        method: 'DELETE',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id }),
      });
      closeModal('deleteModal');
      state.pendingDeleteId = null;
      if (id === state.currentSessionId) clearChatMessages();
      await loadSessions();
      toast('会话已删除', 'success');
    } catch (e) {
      toast('删除失败: ' + e.message, 'error');
    }
  });

  $('btnCollapseSidebar').addEventListener('click', () => $('sidebar').classList.add('collapsed'));
  $('btnExpandSidebar').addEventListener('click', () => $('sidebar').classList.remove('collapsed'));
  $('btnTheme').addEventListener('click', () => applyTheme(state.theme === 'dark' ? 'light' : 'dark'));

  // Attachments
  function renderAttachments() {
    const strip = $('attachStrip');
    strip.innerHTML = '';
    state.attachments.forEach((att, idx) => {
      const chip = document.createElement('div');
      chip.className = 'attach-chip';
      if (att.mime && att.mime.startsWith('image/')) {
        const img = document.createElement('img');
        img.src = att.base64;
        chip.appendChild(img);
      }
      const span = document.createElement('span');
      span.textContent = att.name;
      chip.appendChild(span);
      const rm = document.createElement('button');
      rm.type = 'button';
      rm.textContent = '×';
      rm.addEventListener('click', () => { state.attachments.splice(idx, 1); renderAttachments(); });
      chip.appendChild(rm);
      strip.appendChild(chip);
    });
  }

  async function uploadFiles(files) {
    if (!files || !files.length) return;
    const form = new FormData();
    Array.from(files).forEach((f) => form.append('files', f));
    try {
      const data = await apiJSON('/api/upload', { method: 'POST', body: form });
      (data.files || []).forEach((f) => state.attachments.push({ name: f.name, mime: f.mime, base64: f.url }));
      renderAttachments();
    } catch (err) {
      toast('上传失败: ' + err.message, 'error');
    }
  }

  $('btnAttach').addEventListener('click', () => $('fileInput').click());
  $('fileInput').addEventListener('change', async (e) => { await uploadFiles(e.target.files); $('fileInput').value = ''; });
  $('inputBox').addEventListener('paste', async (e) => {
    const items = Array.from(e.clipboardData?.items || []);
    const imgs = items.filter((it) => it.type.startsWith('image/')).map((it) => it.getAsFile()).filter(Boolean);
    if (imgs.length > 0) { e.preventDefault(); await uploadFiles(imgs); }
  });

  // Floating Confirm Bar
  async function submitConfirm(approved, alwaysAllow = false) {
    const confirmId = state.pendingConfirmId;
    if (!confirmId) return;
    const reason = $('confirmDenyReason').value.trim();
    $('confirmBar').hidden = true;
    state.pendingConfirmId = null;
    try {
      const res = await apiJSON('/api/confirm', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ confirm_id: confirmId, approved, reason, always_allow: alwaysAllow }),
      });
      if (res.session_allowed) state.sessionAllowed = res.session_allowed;
    } catch {}
  }
  $('btnApproveOnce').addEventListener('click', () => submitConfirm(true, false));
  $('btnApproveAlways').addEventListener('click', () => submitConfirm(true, true));
  $('btnDenyTool').addEventListener('click', () => submitConfirm(false, false));

  // Mid-turn Queue UI
  function updateQueueUI(count) {
    state.queuedCount = count;
    if (count > 0) {
      $('queueStrip').hidden = false;
      $('queueText').textContent = `已排队 ${count} 条插队引导消息，将在当前步骤完成后自动注入`;
    } else {
      $('queueStrip').hidden = true;
    }
  }
  $('btnClearQueue').addEventListener('click', async () => {
    try {
      await apiJSON('/api/chat/queue', { method: 'DELETE' });
      updateQueueUI(0);
      toast('已清空插队队列', 'info');
    } catch {}
  });

  function setBusy(busy) {
    state.busy = busy;
    $('btnStop').hidden = !busy;
    $('btnSend').title = busy ? '加入插队引导队列' : '发送';
    if (!busy) {
      $('confirmBar').hidden = true;
      updateQueueUI(0);
    }
  }

  $('btnStop').addEventListener('click', () => {
    if (state.abortCtrl) state.abortCtrl.abort();
  });

  async function sendMessage(overrideText) {
    const text = (overrideText != null ? overrideText : $('inputBox').value).trim();
    if (!text) return;

    const atts = state.attachments.slice();
    state.attachments = [];
    renderAttachments();
    if (overrideText == null) {
      $('inputBox').value = '';
      autoResizeInput();
    }

    // 运行中发送 = 中途插队引导！
    if (state.busy) {
      try {
        const res = await apiJSON('/api/chat/queue', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ message: text, attachments: atts }),
        });
        updateQueueUI(res.queued || 1);
      } catch (e) {
        toast('插队失败: ' + e.message, 'error');
      }
      return;
    }

    appendUserMessage(text, atts);
    let currentTurn = createAssistantTurn(text);

    state.abortCtrl = new AbortController();
    setBusy(true);

    try {
      const res = await fetch('/api/chat/stream', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ message: text, attachments: atts }),
        signal: state.abortCtrl.signal,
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
          case 'chunk':
            if (payload.text) currentTurn.pushChunk(payload.text);
            break;
          case 'tool':
            currentTurn.upsertTool(payload);
            break;
          case 'injected':
            currentTurn.finish();
            appendUserMessage(payload.message || '', payload.attachments || []);
            updateQueueUI(Math.max(0, state.queuedCount - 1));
            currentTurn = createAssistantTurn(payload.message || '');
            break;
          case 'confirm':
            state.pendingConfirmId = payload.confirm_id;
            $('confirmToolName').textContent = payload.name || '';
            $('confirmToolArgs').textContent = formatMaybeJSON(payload.arguments || '{}');
            $('confirmDenyReason').value = '';
            $('confirmBar').hidden = false;
            break;
          case 'metrics':
            updateMetricsBadge(payload);
            break;
          case 'context':
            updateContextPill(payload.tokens || 0, payload.max_tokens || 24000);
            break;
          case 'error':
            currentTurn.setError(payload.error || '执行出错');
            break;
          case 'done':
            currentTurn.finish();
            break;
        }
      };

      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        const blocks = buf.split('\n\n');
        buf = blocks.pop() || '';
        for (const block of blocks) {
          let eventName = 'message';
          const dataLines = [];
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
      setBusy(false);
      state.abortCtrl = null;
      loadSessions();
    }
  }

  function autoResizeInput() {
    const el = $('inputBox');
    el.style.height = 'auto';
    el.style.height = Math.min(el.scrollHeight, 180) + 'px';
  }

  $('inputBox').addEventListener('input', autoResizeInput);
  $('inputBox').addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      sendMessage();
    }
  });
  $('btnSend').addEventListener('click', () => sendMessage());

  document.querySelectorAll('.quick-card').forEach((card) => {
    card.addEventListener('click', () => {
      const prompt = card.getAttribute('data-prompt');
      if (prompt) sendMessage(prompt);
    });
  });

  document.addEventListener('keydown', (e) => {
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault();
      triggerNewSessionModal();
    } else if (e.key === 'Escape') {
      closeDrawer();
      $('modelPopover').hidden = true;
      ['newSessionModal', 'deleteModal'].forEach((id) => { if (!$(id).hidden) closeModal(id); });
    }
  });

  applyTheme(state.theme);
  Promise.all([loadMeta(), loadTools(), loadSessions()]).then(() => {
    if (state.currentSessionId) loadSessionMessages(state.currentSessionId);
  });
})();
