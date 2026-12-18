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
    workspaceFiles: [],
    currentPreviewPath: '',
    mentionMode: null, // 'file' | 'slash' | null
    mentionStartIdx: -1,
    mentionItems: [],
    mentionActiveIdx: 0,
  };

  const SLASH_COMMANDS = [
    { name: '/plan', desc: '切换为只读规划模式 (Read-Only)', action: () => setPermissionMode('readonly') },
    { name: '/ask', desc: '切换为人工审批模式 (Ask)', action: () => setPermissionMode('ask') },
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

  function createAssistantTurn(promptForRetry = '') {
    hideWelcome();
    const row = document.createElement('div');
    row.className = 'msg-row assistant';

    // Thinking 思考流折叠块
    const thinking = document.createElement('div');
    thinking.className = 'thinking-box open';
    thinking.hidden = true;
    thinking.innerHTML = `
      <div class="thinking-head">
        <span class="spinner" id="thinkSpin"></span>
        <span class="thinking-label">思考中…</span>
        <svg class="step-chevron" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="9 18 15 12 9 6"/></svg>
      </div>
      <div class="thinking-body"></div>
    `;
    thinking.querySelector('.thinking-head').addEventListener('click', () => thinking.classList.toggle('open'));
    row.appendChild(thinking);

    // Step Timeline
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
      <button class="msg-act-btn act-copy" type="button" title="复制"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg></button>
      ${promptForRetry ? '<button class="msg-act-btn act-retry" type="button" title="重新生成"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 2v6h-6"/><path d="M3 12a9 9 0 0 1 15-6.7L21 8"/><path d="M3 22v-6h6"/><path d="M21 12a9 9 0 0 1-15 6.7L3 16"/></svg></button>' : ''}
    `;
    row.appendChild(actions);

    $('chatContainer').appendChild(row);
    maybeScrollToBottom();

    const stepMap = new Map();
    let rawText = '', reasoningText = '', hasError = false;
    const turnStart = performance.now();

    const finishThinking = () => {
      if (!reasoningText || thinking.dataset.done === '1') return;
      thinking.dataset.done = '1';
      thinking.classList.remove('open');
      thinking.querySelector('.thinking-head').innerHTML = `
        <span class="tool-dot"></span>
        <span class="thinking-label">已思考 (${reasoningText.length} 字)</span>
        <svg class="step-chevron" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="9 18 15 12 9 6"/></svg>
      `;
    };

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
        if (displayed) {
          finishThinking();
          bubble.innerHTML = renderMarkdown(displayed, isStreaming);
        }
        maybeScrollToBottom();
      },
      () => {
        finishThinking();
        bubble.classList.remove('streaming-cursor');
        if (!rawText && !reasoningText && stepMap.size === 0 && !hasError) { row.remove(); return; }
        if (rawText && !hasError) actions.hidden = false;
      }
    );

    actions.querySelector('.act-copy').addEventListener('click', async () => {
      try { await navigator.clipboard.writeText(rawText); toast('已复制', 'success'); } catch {}
    });
    const retryBtn = actions.querySelector('.act-retry');
    if (retryBtn) retryBtn.addEventListener('click', () => { if (!state.busy && promptForRetry) sendMessage(promptForRetry); });

    return {
      pushReasoning(chunk) {
        if (!chunk) return;
        thinking.hidden = false;
        reasoningText += chunk;
        thinking.querySelector('.thinking-body').textContent = reasoningText;
        maybeScrollToBottom();
      },
      setStaticReasoning(full) {
        if (!full) return;
        thinking.hidden = false;
        reasoningText = full;
        thinking.querySelector('.thinking-body').textContent = full;
        finishThinking();
      },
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
        finishThinking();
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
        if (entry.phase === 'start' || entry.phase === 'confirm') ind.innerHTML = '<span class="spinner"></span>';
        else ind.innerHTML = `<span class="tool-dot ${entry.phase === 'done' ? '' : entry.phase}"></span>`;

        entry.item.querySelector('.tool-name').textContent = entry.name;
        const durMap = { start: '执行中', confirm: '待审批', denied: '已拒绝', done: `${Math.max(1, Math.round(performance.now() - entry.startedAt))} ms`, error: '失败' };
        entry.item.querySelector('.step-dur').textContent = durMap[entry.phase] || entry.phase;

        const bodyEl = entry.item.querySelector('.step-item-body');
        bodyEl.innerHTML = '';
        if (evt.arguments) {
          const argPre = document.createElement('div');
          argPre.textContent = '参数:\n' + formatMaybeJSON(evt.arguments) + '\n';
          bodyEl.appendChild(argPre);
        }
        if (evt.detail) {
          if (evt.detail.includes('```diff\n')) {
            const m = evt.detail.match(/```diff\n([\s\S]*?)```/);
            if (m) {
              const header = document.createElement('div');
              header.textContent = evt.detail.split('```diff')[0];
              bodyEl.appendChild(header);
              const diffBox = document.createElement('div');
              diffBox.innerHTML = renderDiffHtml(m[1]);
              bodyEl.appendChild(diffBox);
            } else {
              bodyEl.appendChild(document.createTextNode('输出:\n' + evt.detail));
            }
          } else {
            bodyEl.appendChild(document.createTextNode('输出:\n' + evt.detail));
          }
        }
        updateTimelineSummary();
        maybeScrollToBottom();
      },
    };
  }

  function formatMaybeJSON(s) { try { return JSON.stringify(JSON.parse(s), null, 2); } catch { return s; } }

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

  function openWorkbenchTab(tabName) {
    $('rightWorkbench').classList.remove('collapsed');
    document.querySelectorAll('.wb-tab').forEach((t) => t.classList.toggle('active', t.getAttribute('data-wb') === tabName));
    document.querySelectorAll('.wb-pane').forEach((p) => p.classList.toggle('active', p.id === `wb-${tabName}`));
    if (tabName === 'tools') loadTools();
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

  async function previewFile(relPath) {
    try {
      const data = await apiJSON(`/api/fs/read?path=${encodeURIComponent(relPath)}`);
      state.currentPreviewPath = data.path;
      $('previewPath').textContent = `${data.path} (${data.lines} 行)`;
      $('btnCiteFile').hidden = false;
      const lines = (data.content || '').split('\n');
      const rows = lines.map((line, i) => `<tr><td class="code-ln">${i + 1}</td><td class="code-txt">${highlightCode(line, data.ext)}</td></tr>`).join('');
      $('previewContent').innerHTML = `<table class="code-table">${rows}</table>`;
      openWorkbenchTab('preview');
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
    auto: { label: '自动模式', icon: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><polygon points="13 2 3 14 12 14 11 22 21 10 12 10 13 2"/></svg>' },
  };

  function renderPermissionUI() {
    document.querySelectorAll('.perm-item').forEach((b) => b.classList.toggle('active', b.getAttribute('data-perm') === state.permissionMode));
    document.querySelectorAll('#drawerPermCards .perm-card').forEach((c) => c.classList.toggle('active', c.getAttribute('data-perm') === state.permissionMode));
    const names = { readonly: '只读', ask: '审批', auto: '自动' };
    $('sbPerm').textContent = `权限: ${names[state.permissionMode] || state.permissionMode}`;
    const meta = PERM_META[state.permissionMode] || PERM_META.ask;
    const picker = $('permSwitch');
    if (picker) picker.dataset.mode = state.permissionMode;
    if ($('permTriggerIcon')) $('permTriggerIcon').innerHTML = meta.icon;
    if ($('permTriggerLabel')) $('permTriggerLabel').textContent = meta.label;
  }

  function renderPermissionsPane() {
    renderPermissionUI();
    $('allowlistBox').innerHTML = state.sessionAllowed.length
      ? state.sessionAllowed.map((n) => `<span class="tag-chip">${escapeHtml(n)}</span>`).join('')
      : '<span class="pane-sub">暂无免审批工具</span>';
    $('riskyToolsBox').innerHTML = state.riskyTools.map((n) => `<span class="tag-chip">${escapeHtml(n)}</span>`).join('');
  }

  async function setPermissionMode(mode) {
    try {
      const res = await apiJSON('/api/permissions', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ mode }) });
      state.permissionMode = res.mode;
      state.sessionAllowed = res.session_allowed || [];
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
      renderPermissionsPane();
      toast('已重置白名单', 'success');
    } catch {}
  });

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

  async function loadMeta() {
    try {
      const meta = await apiJSON('/api/meta');
      Platform.init(meta.mode || 'web');
      $('sbWorkdir').textContent = meta.workdir || 'workspace';
      state.currentModel = meta.model || '';
      state.models = meta.models || [];
      state.permissionMode = meta.permission_mode || 'ask';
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
  function renderSessions() {
    const list = $('sessionList'); list.innerHTML = '';
    const active = state.sessions.find((s) => s.id === state.currentSessionId);
    $('currentSessionTitle').textContent = active ? active.title : '默认会话';
    state.sessions.forEach((s) => {
      const item = document.createElement('div');
      item.className = 'session-item' + (s.id === state.currentSessionId ? ' active' : '');
      item.innerHTML = `
        <svg class="session-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/></svg>
        <div class="session-info"><div class="session-title">${escapeHtml(s.title)}</div><div class="session-sub">${escapeHtml(s.updated_at || '')}</div></div>
        <button class="session-del" type="button" title="删除会话">✕</button>`;
      item.addEventListener('click', (e) => { if (!e.target.closest('.session-del')) switchSession(s.id); });
      item.querySelector('.session-del').addEventListener('click', (e) => {
        e.stopPropagation(); state.pendingDeleteId = s.id;
        $('deleteModalDesc').textContent = `确定删除会话「${s.title}」吗？`;
        openModal('deleteModal');
      });
      list.appendChild(item);
    });
    SessionTabs.render();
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
      clearChatMessages(); updateContextPill(0); await loadSessions();
    } catch (e) { toast('新建失败: ' + e.message, 'error'); }
  });
  $('newSessionTitleInput').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('confirmNewSession').click(); });
  $('confirmDeleteSession').addEventListener('click', async () => {
    const id = state.pendingDeleteId; if (!id) return;
    try {
      await apiJSON('/api/sessions', { method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id }) });
      closeModal('deleteModal'); state.pendingDeleteId = null;
      if (id === state.currentSessionId) clearChatMessages();
      await loadSessions(); toast('已删除', 'success');
    } catch (e) { toast('删除失败: ' + e.message, 'error'); }
  });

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
  $('btnAttach').addEventListener('click', () => $('fileInput').click());
  $('fileInput').addEventListener('change', async (e) => { await uploadFiles(e.target.files); $('fileInput').value = ''; });
  $('inputBox').addEventListener('paste', async (e) => {
    const imgs = Array.from(e.clipboardData?.items || []).filter((it) => it.type.startsWith('image/')).map((it) => it.getAsFile()).filter(Boolean);
    if (imgs.length > 0) { e.preventDefault(); await uploadFiles(imgs); }
  });

  // Confirm Bar & Queue
  async function submitConfirm(approved, alwaysAllow = false) {
    const confirmId = state.pendingConfirmId; if (!confirmId) return;
    const reason = $('confirmDenyReason').value.trim();
    $('confirmBar').hidden = true; state.pendingConfirmId = null;
    try {
      const res = await apiJSON('/api/confirm', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ confirm_id: confirmId, approved, reason, always_allow: alwaysAllow }) });
      if (res.session_allowed) state.sessionAllowed = res.session_allowed;
      TaskCenter.recordApproval(confirmId, approved, alwaysAllow, reason);
    } catch {}
  }
  $('btnApproveOnce').addEventListener('click', () => submitConfirm(true, false));
  $('btnApproveAlways').addEventListener('click', () => submitConfirm(true, true));
  $('btnDenyTool').addEventListener('click', () => submitConfirm(false, false));

  function updateQueueUI(count) {
    state.queuedCount = count;
    $('queueStrip').hidden = count <= 0;
    if (count > 0) $('queueText').textContent = `已排队 ${count} 条插队引导消息，将在当前步骤后注入`;
  }
  $('btnClearQueue').addEventListener('click', async () => {
    try { await apiJSON('/api/chat/queue', { method: 'DELETE' }); updateQueueUI(0); } catch {}
  });

  function setBusy(busy) {
    state.busy = busy;
    $('btnStop').hidden = !busy;
    if (!busy) { $('confirmBar').hidden = true; updateQueueUI(0); }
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
        const res = await apiJSON('/api/chat/queue', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ message: text, attachments: atts }) });
        updateQueueUI(res.queued || 1);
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
          case 'steps': renderLiveSteps(payload.steps || []); break;
          case 'fs_changed': loadChanges(); loadFileTree(); loadWorkspaceFiles(); break;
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
      ['newSessionModal', 'deleteModal'].forEach((id) => { if (!$(id).hidden) closeModal(id); });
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
    init(mode) {
      this.mode = mode === 'desktop' ? 'desktop' : 'web';
      const app = this.mode === 'desktop';
      // 原生能力必须同时满足「桌面模式」与「原生桥探测成功」，避免仅凭 mode 点亮
      // 实际不可用的入口。appExtra 是纯前端增量，不依赖宿主桥。
      const bridged = app && HostBridge.available;
      this.cap = {
        hostFS: bridged,
        nativeWindow: bridged,
        appExtra: app,
        allowShell: app,
        unrestrictedFS: app,
        hostBridge: HostBridge.available,
      };
      document.documentElement.dataset.platform = this.mode;
      $('modeBadge').textContent = app ? 'DESKTOP' : 'WEB';
      $('sbHost').textContent = app ? '本地宿主' : '沙箱模式';
      $('wsPath').textContent = $('sbWorkdir').textContent || '—';
      document.querySelectorAll('[data-cap]').forEach((el) => {
        const need = (el.dataset.cap || '').split(/\s+/).filter(Boolean);
        const on = need.every((k) => !!this.cap[k]);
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
    async probe() {
      try {
        const res = await fetch('/api/native/ping', { cache: 'no-store' });
        const data = await res.json().catch(() => ({}));
        this.available = res.ok && data.native === true;
      } catch (_) {
        this.available = false;
      }
      // 桥就绪后重算能力表，点亮 native-window / host-fs 槽位。
      Platform.init(Platform.mode);
      return this.available;
    },
    bind() {
      const map = { winMinimize: 'window.minimize', winMaximize: 'window.maximize', winClose: 'window.close' };
      Object.keys(map).forEach((id) => {
        const el = $(id);
        if (el) el.addEventListener('click', () => this.call(map[id]));
      });
      const ws = $('btnSwitchWorkspace');
      if (ws) ws.addEventListener('click', () => this.call('workspace.pick'));
    },
    async call(action) {
      if (!this.available) {
        toast('原生能力不可用（需桌面宿主）：' + action, 'info');
        return { ok: false };
      }
      try {
        const res = await apiJSON('/api/native/call', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ action }),
        });
        if (action === 'workspace.pick' && res.ok && res.path) {
          $('wsPath').textContent = res.path;
          toast('工作区已切换：' + res.path, 'success');
        }
        return res;
      } catch (e) {
        toast('宿主调用失败：' + e.message, 'error');
        return { ok: false };
      }
    },
  };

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
        { name: '权限：自动放行', hint: 'Auto', run: () => setPermissionMode('auto') },
        view('sessions', '会话列表'), view('explorer', '资源管理器'), view('changes', '源码变更'),
        wb('preview', '代码 / Diff'), wb('tools', '工具'), wb('permissions', '权限'),
        wb('metrics', '指标'), wb('config', '知识库与提示词'), wb('extensions', '扩展'),
        wb('tasks', '任务中心'), wb('settings', '设置'),
        { name: '刷新文件树', hint: 'Explorer', run: () => loadFileTree() },
        { name: '刷新 Git 变更', hint: 'Changes', run: () => loadChanges() },
        { name: '刷新运行指标', hint: 'Metrics', run: () => refreshMetrics() },
        { name: '清空插队队列', hint: 'Queue', run: async () => { try { await apiJSON('/api/chat/queue', { method: 'DELETE' }); updateQueueUI(0); } catch {} } },
        { name: '扩展：生成一个新插件方案', hint: '创造模式', run: () => Extensions.createPrompt() },
        { name: '添加附件', hint: '上传', run: () => $('fileInput').click() },
        { name: '切换工作区目录', hint: '桌面', cap: 'host-fs', run: () => HostBridge.call('workspace.pick') },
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
            const off = c.cap && !Platform.cap[c.cap];
            return `<div class="cmd-item ${i === this.active ? 'active' : ''} ${off ? 'off' : ''}" data-idx="${i}"><span class="cmd-name">${escapeHtml(c.name)}</span><span class="cmd-hint">${escapeHtml(off ? '需桌面端' : (c.hint || ''))}</span></div>`;
          }).join('')
        : '<div class="cmd-empty">没有匹配的命令</div>';
      $('cmdCount').textContent = this.filtered.length + ' 条';
      list.onclick = (e) => { const row = e.target.closest('.cmd-item'); if (row) this.exec(Number(row.dataset.idx)); };
    },
    exec(idx) {
      const c = this.filtered[idx]; if (!c) return;
      this.close();
      if (c.cap && !Platform.cap[c.cap]) { toast('该命令需要桌面端宿主支持（阶段 4 桥接后可用）', 'info'); return; }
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
          <div class="settings-row"><span>默认权限模式</span><div class="seg">${seg('defaultPerm', 'readonly', '只读')}${seg('defaultPerm', 'ask', '询问')}${seg('defaultPerm', 'auto', '自动')}</div></div>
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
            <div><span>窗口控制</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已连接' : '需桥接'}</span></div>
            <div><span>本地工作区切换</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已连接' : '需桥接'}</span></div>
            <div><span>全局快捷键 / 系统托盘</span><span class="host-badge ${hostOk ? 'ok' : ''}">${hostOk ? '已连接' : '需桥接'}</span></div>
          </div>
          <div class="pane-sub">当前为纯 UI 模式：能力入口按平台显示，原生动作需阶段 4 的 Wails 桥接。</div>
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
  SessionTabs.render();
  Promise.all([loadMeta(), loadTools(), loadSessions(), loadWorkspaceFiles(), loadChanges()]).then(async () => {
    // 元数据已确定 mode，此时探测原生桥；成功则重算能力表点亮 App 专属入口。
    await HostBridge.probe();
    if (state.currentSessionId) loadSessionMessages(state.currentSessionId);
  });
})();
