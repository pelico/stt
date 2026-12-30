'use strict';

const $ = id => document.getElementById(id);
const esc = s => String(s ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const fmtTime = ts => { if (!ts) return ''; const d = new Date(ts.length === 19 ? ts+'Z' : ts); return isNaN(d) ? '' : d.toLocaleTimeString('zh-CN',{hour12:false}); };
const fmtLag = s => s == null ? '—' : s < 60 ? Math.round(s)+'s' : s < 3600 ? Math.round(s/60)+'m' : (s/3600).toFixed(1)+'h';

let ws = null, listening = false, liveItems = 0, logAfter = 0, logPaused = false, logTimer = null;
let settingsCache = null, historyPage = 1, historyPageSize = 20, historyTotal = 0, historyKeyword = '';
let audioCtx = null, audioBuf = [], audioPlaying = false, audioStarted = false, nextPlayTime = 0;
const AUDIO_SR = 16000, AUDIO_CHUNK = 1920, AUDIO_PREROLL = 6400;

// ---------- 声纹标注 ----------
// 设计：GCP sensevoice 在转写响应里顺带返回 speaker；这里只做透传展示 + 顺手标注建库。
// 事件委托挂在 document 上，历史列表重渲染后无需重新绑定。
const SPEAKER_ON = true;
let speakerNames = [], spkMenu = null;

function spkLabel(name, score) {
  if (!name) return '+ 说话人';
  if (name === '__skip__') return '混说';
  return name + (score ? ' ' + Math.round(parseFloat(score) * 100) + '%' : '');
}
function spkClass(name) {
  let c = 'spk-tag' + (name === '__skip__' ? ' skipped' : name ? ' named' : '');
  if (name && name !== '__skip__') c += ' ' + spkColorClass(name);
  return c;
}
// 不同说话人分配不同淡色：名字哈希打底 + 已用色去重（分配结果存 localStorage），
// 同名同色、跨刷新稳定；≤8 人时保证互不撞色（纯哈希会撞，比如「月月」「悠悠」都落在 0 号色）
let spkColorMap = {};
try { spkColorMap = JSON.parse(localStorage.getItem('spkColors') || '{}') || {}; } catch { spkColorMap = {}; }
function spkColorClass(name) {
  if (spkColorMap[name] === undefined) {
    let h = 0;
    for (let i = 0; i < name.length; i++) h = (h * 31 + name.charCodeAt(i)) >>> 0;
    let idx = h % 8;
    const used = new Set(Object.values(spkColorMap));
    if (used.has(idx)) for (let k = 0; k < 8; k++) if (!used.has(k)) { idx = k; break; }
    spkColorMap[name] = idx;
    try { localStorage.setItem('spkColors', JSON.stringify(spkColorMap)); } catch {}
  }
  return 'spk-c' + spkColorMap[name];
}
function refreshSpkTag(tag, msg) {
  if (!tag) return;
  tag.className = spkClass(msg.speaker);
  tag.textContent = spkLabel(msg.speaker, msg.speaker_score);
  tag.dataset.id = String(msg.id);
  tag.title = msg.speaker ? '点击修改标注' : '点击标注说话人';
}
function applySpeakerUpdate(m) {
  document.querySelectorAll('.spk-tag').forEach(tag => {
    if (tag.dataset.id === String(m.id)) {
      tag.className = spkClass(m.speaker);
      tag.textContent = spkLabel(m.speaker, m.speaker_score);
    }
  });
}
function closeSpkMenu() { if (spkMenu) { spkMenu.remove(); spkMenu = null; } }
async function openSpkMenu(anchor) {
  closeSpkMenu();
  const menu = document.createElement('div');
  menu.className = 'spk-menu';
  const rect = anchor.getBoundingClientRect();
  menu.style.top = (rect.bottom + 4) + 'px';
  menu.style.left = Math.max(4, Math.min(rect.left, window.innerWidth - 150)) + 'px';
  const all = speakerNames.slice().concat(['__new__', '__skip__', '__clear__']);
  all.forEach(name => {
    const b = document.createElement('button');
    if (name === '__new__') { b.textContent = '＋ 新增成员…'; b.className = 'muted'; }
    else if (name === '__skip__') { b.textContent = '× 这段混了，跳过'; b.className = 'muted'; }
    else if (name === '__clear__') { b.textContent = '清除标注'; b.className = 'muted'; }
    else b.textContent = name;
    b.addEventListener('click', async e => {
      e.stopPropagation();
      let value = name;
      if (name === '__new__') {
        value = (window.prompt('成员称呼（如：爸爸）') || '').trim();
        if (!value) return;
      }
      if (name === '__clear__') value = '';
      await submitSpeaker(anchor, value);
      closeSpkMenu();
    });
    menu.appendChild(b);
  });
  document.body.appendChild(menu);
  spkMenu = menu;
}
async function submitSpeaker(anchor, name) {
  const id = anchor.dataset.id;
  try {
    const data = await api('/api/transcripts/' + encodeURIComponent(id) + '/speaker', {
      method: 'POST', body: JSON.stringify({ name }),
    });
    anchor.className = spkClass(data.speaker);
    anchor.textContent = spkLabel(data.speaker, data.speaker_score);
    if (name && name !== '__skip__' && !speakerNames.includes(name)) speakerNames.push(name);
    toast(name === '__skip__' ? '已标记混说' : name ? '已标注：' + name : '已清除标注');
  } catch (e) { toast('标注失败：' + (e.message || '未知错误')); }
}
async function loadSpeakerNames() {
  try {
    const d = await api('/api/speakers');
    speakerNames = d.names || [];
  } catch (e) { /* 声纹服务不可用时静默降级 */ }
}
document.addEventListener('click', e => {
  const tag = e.target.closest && e.target.closest('.spk-tag');
  if (tag) { e.stopPropagation(); openSpkMenu(tag); }
  else closeSpkMenu();
});

async function api(path, opts={}) {
  const r = await fetch(path, {headers:{'Content-Type':'application/json'}, ...opts});
  if (r.status === 401) { location.href = '/login'; throw new Error('unauthorized'); }
  const data = await r.json().catch(()=>({}));
  if (!r.ok) throw new Error(data.detail || ('HTTP '+r.status));
  return data;
}

function toast(msg) {
  const t = $('toast'); t.textContent = msg; t.classList.add('show');
  clearTimeout(t._timer); t._timer = setTimeout(()=>t.classList.remove('show'), 2200);
}

function setStatus(text, level='') {
  $('status').textContent = text;
  $('status-dot').className = 'dot' + (level ? ' '+level : '');
}

function connectWS() {
  const token = new URLSearchParams(location.search).get('token') || '';
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  ws = new WebSocket(`${proto}//${location.host}/ws${token ? '?token='+encodeURIComponent(token) : ''}`);
  ws.onopen = () => {
    setStatus('已连接', 'ok'); fetchHealth();
    // 断线重连后服务端 WSClient 的 listening 状态是全新的（false）：按钮还亮着
    // 就必须重新订阅音频，否则页面显示在播放但没有声音。
    if (listening && audioCtx) {
      audioBuf = []; audioStarted = false; nextPlayTime = 0;
      try { ws.send(JSON.stringify({type:'listen', on:true})); } catch (e) {}
    }
  };
  ws.onclose = () => { setStatus('重连中…', 'warn'); setTimeout(connectWS, 2000); };
  ws.onerror = () => setStatus('连接异常', 'err');
  ws.onmessage = ev => {
    if (ev.data instanceof ArrayBuffer) {
      if (listening && audioCtx) {
        const i16 = new Int16Array(ev.data);
        for (let i=0;i<i16.length;i++) audioBuf.push(i16[i]);
      }
      return;
    }
    if (ev.data instanceof Blob) { ev.data.arrayBuffer().then(b=>{ if(listening&&audioCtx){const i16=new Int16Array(b);for(let i=0;i<i16.length;i++)audioBuf.push(i16[i]);} }); return; }
    let m; try { m = JSON.parse(ev.data); } catch { return; }
    if (m.type === 'transcript') onTranscript(m);
    else if (m.type === 'speaker') applySpeakerUpdate(m);
    else if (m.type === 'vad') onVAD(m);
    else if (m.type === 'asr_state') { setStatus(m.blocked ? '识别熔断' : '已连接', m.blocked ? 'err' : 'ok'); toast(m.blocked ? '识别服务连续失败，熔断 '+m.retry_in+'s' : '识别服务已恢复'); }
    else if (m.type === 'stream') { $('stream-state').textContent = m.paused ? '时段外挂起' : '运行中'; }
  };
}

function onTranscript(m) {
  const box = $('live-content');
  if (box.querySelector('.transcript-empty')) box.innerHTML = '';
  const div = document.createElement('div');
  div.className = 'line new';
  // 短段（<2s）没落盘不能注册声纹，但 GCP 照样返回判断结果——有名字就必须显示
  const showSpk = SPEAKER_ON && m.id && ((m.duration_sec||0) >= 2 || !!m.speaker);
  div.innerHTML = `<span class="time">${esc(fmtTime(m.timestamp))}</span>` +
    (showSpk ? `<button class="spk-tag" data-id="${esc(m.id)}"></button>` : '') +
    `<span class="text">${esc(m.text)}</span>` +
    `<span class="tag">${esc(m.duration_sec||0)}s</span>`;
  if (showSpk) refreshSpkTag(div.querySelector('.spk-tag'), m);
  // newest first: prepend instead of append, keep viewport at top
  box.insertBefore(div, box.firstChild);
  box.scrollTop = 0;
  while (box.children.length > 30) box.removeChild(box.lastChild);
  liveItems++; $('live-count').textContent = liveItems+' 条';
  setTimeout(()=>div.classList.remove('new'), 1500);
  // keep the history panel in sync only when viewing the newest page unfiltered
  if (historyPage === 1 && !historyKeyword) {
    const h = $('history-list');
    if (h.innerText.includes('暂无')) h.innerHTML = '';
    h.insertAdjacentHTML('afterbegin', transcriptItem(m));
    while (h.children.length > historyPageSize) h.removeChild(h.lastChild);
  }
}

function transcriptItem(m) {
  const showSpk = SPEAKER_ON && m.id && ((m.duration_sec||0) >= 2 || !!m.speaker);
  const spk = showSpk
    ? `<button class="${esc(spkClass(m.speaker))}" data-id="${esc(m.id)}">${esc(spkLabel(m.speaker, m.speaker_score))}</button>` : '';
  return `<div class="history-item"><div class="meta"><span>${esc(fmtTime(m.timestamp))}</span><span>${esc(m.engine||'')}</span><span>${esc(m.duration_sec||0)}s</span></div><div style="display:flex;align-items:center;gap:8px">${spk}<span style="flex:1;min-width:0">${esc(m.text)}</span></div></div>`;
}

// 电平条、门限块、拖动条共用同一个 dBFS 坐标系，避免拖动后门限块与电平条错位。
const RMS_MIN = -80, RMS_MAX = -10;
const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));
const rmsPct = v => clamp((v - RMS_MIN) / (RMS_MAX - RMS_MIN) * 100, 0, 100);

function onVAD(m) {
  const pct = rmsPct(m.level);
  $('vad-level').style.width = pct+'%';
  $('level_dbfs').textContent = m.level.toFixed(1);
  $('vad-badge').textContent = m.active ? '语音中' : (m.speech ? '检测到语音' : '静音');
  $('vad-badge').style.color = m.active ? 'var(--green)' : 'var(--muted)';
  $('vad-stats').textContent = m.segments+' / '+m.dropped;
  $('m-lag').textContent = fmtLag(m.lag_sec);
  $('queue-mode').textContent = m.mode === 'durable' ? '完整优先' : '实时优先';
  $('m-backlog').textContent = m.backlog;
  $('m-totals').textContent = (m.enq||0)+' / '+(m.deq||0);
}

function thresholdPct(v) { return rmsPct(v); }
function syncThresholdMarker() {
  const v = parseInt($('live_rms').value, 10);
  const el = $('vad-threshold');
  if (el) el.style.left = thresholdPct(v)+'%';
  const wrap = $('meter-wrap');
  if (wrap) {
    wrap.setAttribute('aria-valuenow', String(v));
    wrap.setAttribute('aria-valuetext', v+' dBFS');
  }
}
function syncThresholdLabel() {
  const v = $('live_rms').value;
  $('live_rms_val').textContent = v+' dBFS';
  syncThresholdMarker();
}
let thresholdDragging = false, thresholdCommitTimer = null;
function setThresholdFromClientX(clientX) {
  const wrap = $('meter-wrap');
  const r = wrap.getBoundingClientRect();
  if (!r.width) return;
  const pct = clamp((clientX - r.left) / r.width, 0, 1);
  $('live_rms').value = String(Math.round(RMS_MIN + pct * (RMS_MAX - RMS_MIN)));
  syncThresholdLabel();
}
function initThresholdDrag() {
  const wrap = $('meter-wrap');
  if (!wrap) return;
  wrap.addEventListener('pointerdown', e => {
    e.preventDefault();
    thresholdDragging = true;
    wrap.setPointerCapture?.(e.pointerId);
    setThresholdFromClientX(e.clientX);
  });
  wrap.addEventListener('pointermove', e => {
    if (thresholdDragging) setThresholdFromClientX(e.clientX);
  });
  const finish = () => {
    if (!thresholdDragging) return;
    thresholdDragging = false;
    commitThreshold();
  };
  wrap.addEventListener('pointerup', finish);
  wrap.addEventListener('pointercancel', finish);
  wrap.addEventListener('keydown', e => {
    const step = e.key === 'PageUp' || e.key === 'PageDown' ? 5 : 1;
    let v = parseInt($('live_rms').value, 10);
    if (e.key === 'ArrowRight' || e.key === 'ArrowUp' || e.key === 'PageUp') v += step;
    else if (e.key === 'ArrowLeft' || e.key === 'ArrowDown' || e.key === 'PageDown') v -= step;
    else if (e.key === 'Home') v = RMS_MIN;
    else if (e.key === 'End') v = RMS_MAX;
    else return;
    e.preventDefault();
    $('live_rms').value = String(clamp(v, RMS_MIN, RMS_MAX));
    syncThresholdLabel();
    clearTimeout(thresholdCommitTimer);
    thresholdCommitTimer = setTimeout(commitThreshold, 150);
  });
}
async function commitThreshold() {
  const value = parseInt($('live_rms').value,10);
  try {
    await api('/api/settings', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({vad_rms_dbfs:value})});
    // keep the settings drawer field in sync with this quick slider
    const f = $('f-vad_rms_dbfs');
    if (f) { f.value = value; const b=$('f-vad_rms_dbfs-v'); if (b) b.textContent = value; }
    toast('能量门限已设为 '+value+' dBFS');
  } catch(e) { toast('门限保存失败'); }
}

async function fetchHealth() {
  if (document.hidden) return; // 页面在后台时暂停轮询
  try {
    const h = await api('/api/health');
    const d = h.diagnostics || {};
    $('m-calls').textContent = d.calls || 0;
    $('m-sr').textContent = (d.success||0)+' / '+(d.failed||0);
    $('m-last').textContent = (d.last_sec||'—') + (d.last_sec && d.last_sec !== '—' ? 's' : '');
    $('m-p95').textContent = (d.p95_sec||'—') + (d.p95_sec && d.p95_sec !== '—' ? 's' : '');
    $('diag-summary').textContent = d.queue_ctx || '—';
    $('m-backlog').textContent = h.queue_backlog ?? 0;
    $('m-lag').textContent = fmtLag(h.queue_lag_sec);
    const t = h.queue_totals || {};
    $('m-totals').textContent = (t.enqueued||0)+' / '+(t.done||0);
    $('rtsp-url').textContent = h.rtsp_url || '—';
    $('rtsp-url').title = h.rtsp_url || '';
    $('engine-tag').textContent = h.asr_engine || '—';
    $('engine-line').textContent = (h.asr_engine||'')+' · '+h.queue_mode;
    $('asr-state').textContent = h.asr_blocked ? '熔断中' : (h.asr_enabled ? (h.asr_active ? '识别中' : '时段外') : '已暂停');
    $('asr-state').style.color = h.asr_blocked ? 'var(--red)' : (h.asr_active ? 'var(--green)' : 'var(--muted)');
    $('asr-toggle').textContent = h.asr_enabled ? '⏸ 暂停识别' : '▶ 恢复识别';
    $('stream-toggle').textContent = h.stream_enabled ? '⏸ 停止拉流' : '▶ 开启拉流';
    $('stream-state').textContent = !(h.rtsp_url || '').trim() ? '未配置音频流' : (!h.stream_enabled ? '已手动停止' : (h.stream_paused ? '时段外挂起' : (h.stream_running ? '运行中' : '未启动')));
  } catch(e) {}
}

async function loadHistory(reset=false) {
  if (reset) { historyPage = 1; }
  try {
    const offset = (historyPage-1)*historyPageSize;
    const d = await api(`/api/transcripts?limit=${historyPageSize}&offset=${offset}&keyword=${encodeURIComponent(historyKeyword)}`);
    historyTotal = d.total || 0;
    const pages = Math.max(1, Math.ceil(historyTotal/historyPageSize));
    if (historyPage > pages) { historyPage = pages; return loadHistory(); }
    $('history-total').textContent = historyTotal+' 条';
    $('history-list').innerHTML = d.items.length ? d.items.map(transcriptItem).join('') : '<div style="color:var(--muted);font-size:13px">暂无记录</div>';
    $('history-page').textContent = historyPage+' / '+pages;
    $('history-prev').disabled = historyPage <= 1;
    $('history-next').disabled = historyPage >= pages;
  } catch(e) {}
}

async function clearHistory() {
  if (!confirm('确定清空全部识别历史？此操作不可撤销。')) return;
  try {
    await api('/api/transcripts', {method:'DELETE'});
    historyPage = 1;
    await loadHistory(true);
    toast('识别历史已清空');
  } catch(e) { toast('清空失败：'+(e.message||'未知错误')); }
}

function toggleListen() {
  listening = !listening;
  $('listen-btn').textContent = listening ? '⏹ 停止播放' : '▶ 播放';
  $('listen-btn').classList.toggle('primary', listening);
  if (ws && ws.readyState === 1) ws.send(JSON.stringify({type:'listen', on:listening}));
  if (listening) {
    if (!audioCtx) initAudio();
    else { audioCtx.resume(); audioPlaying = true; audioBuf = []; audioStarted = false; scheduleAudio(); }
  } else if (audioCtx) {
    audioPlaying = false;
    audioBuf = [];
    audioCtx.suspend();
  }
}

function initAudio() {
  audioCtx = new (window.AudioContext||window.webkitAudioContext)({sampleRate:AUDIO_SR});
  audioBuf = [];
  audioPlaying = true;
  audioStarted = false;
  nextPlayTime = 0;
  scheduleAudio();
}

// Schedule every chunk on the AudioContext clock so playback is gap-free.
// A preroll buffer absorbs network jitter; chunks are concatenated at exact times.
function scheduleAudio() {
  if (!audioCtx || !audioPlaying) return;
  if (!audioStarted) {
    if (audioBuf.length < AUDIO_PREROLL) { setTimeout(scheduleAudio, 20); return; }
    audioStarted = true;
    nextPlayTime = audioCtx.currentTime + 0.05;
  }
  // If the timeline fell behind (tab throttled / buffer starved), resync.
  if (nextPlayTime < audioCtx.currentTime) {
    nextPlayTime = audioCtx.currentTime + 0.02;
    if (audioBuf.length < AUDIO_CHUNK) { setTimeout(scheduleAudio, 20); return; }
  }
  while (audioBuf.length >= AUDIO_CHUNK) {
    const chunk = audioBuf.splice(0, AUDIO_CHUNK);
    const buf = audioCtx.createBuffer(1, chunk.length, AUDIO_SR);
    const f32 = new Float32Array(chunk.length);
    for (let i=0;i<chunk.length;i++) f32[i] = chunk[i] / 32768;
    buf.copyToChannel(f32, 0);
    const src = audioCtx.createBufferSource();
    src.buffer = buf;
    src.connect(audioCtx.destination);
    src.start(nextPlayTime);
    nextPlayTime += chunk.length / AUDIO_SR;
  }
  setTimeout(scheduleAudio, 25);
}

async function toggleASR() {
  const cur = await api('/api/settings').catch(()=>null);
  if (!cur) return;
  const next = !cur.values.asr_enabled;
  await api('/api/settings', {method:'POST', body:JSON.stringify({asr_enabled:next})});
  toast(next ? '识别已恢复' : '识别已暂停');
  fetchHealth();
}

async function toggleStream() {
  const cur = await api('/api/settings').catch(()=>null);
  if (!cur) return;
  const next = !cur.values.stream_enabled;
  await api('/api/settings', {method:'POST', body:JSON.stringify({stream_enabled:next})});
  toast(next ? '拉流已开启' : '拉流已停止');
  fetchHealth();
}

// ---------- settings drawer ----------
const FIELDS = [
  ['基础', [
    ['rtsp_url','RTSP 地址','text','摄像头流地址，修改后立即重连'],
    ['asr_engine','识别引擎','select',null,['aliyun','tencent','openai']],
    ['asr_language','识别语言','select',null,['zh','en','auto']],
    ['access_password','访问口令','password','留空表示不修改；设置后全部会话需重新登录'],
  ]],
  ['阿里云百炼', [
    ['dashscope_api_key','DashScope API Key','password','留空表示不修改'],
    ['asr_model','模型','text','paraformer-realtime-v2'],
  ]],
  ['腾讯云', [
    ['tencent_secret_id','SecretId','password','留空表示不修改'],
    ['tencent_secret_key','SecretKey','password','留空表示不修改'],
    ['tencent_region','地域','text','ap-shanghai'],
  ]],
  ['OpenAI 兼容', [
    ['openai_base_url','接口地址','text','https://api.openai.com/v1'],
    ['openai_api_key','API Key','password','留空表示不修改'],
    ['openai_model','模型','text','whisper-1'],
  ]],
  ['VAD 切句', [
    ['vad_engine','VAD 引擎','select','webrtc=WebRTC VAD 质量好；energy=纯能量门限，弱设备(armv7)选它 CPU 低',['webrtc','energy']],
    ['vad_mode','灵敏度 (0-3)','range','越大越严格'],
    ['vad_frame_ms','分析帧长','select',null,['10','20','30']],
    ['vad_silence_frames','断句静音帧数','number','20 帧 × 30ms = 600ms'],
    ['vad_min_speech_frames','最短语音帧数','number','10 帧 = 300ms'],
    ['vad_min_speech_ratio','有效语音占比','range','0-1'],
    ['vad_rms_dbfs','能量门限 (dBFS)','range','-80 ~ -10'],
    ['vad_preroll_ms','句首补帧 (ms)','number','避免吞字头'],
    ['vad_tail_pad_ms','句尾保留 (ms)','number','给 ASR 留出收尾静音'],
    ['vad_max_segment_sec','单段最长 (s)','number','5-60，太长会从词中间切断'],
  ]],
  ['音频处理', [
    ['ffmpeg_highpass','高通滤波 (Hz)','number','0 关闭'],
    ['ffmpeg_timeout','拉流超时 (s)','number','5-120'],
    ['ffmpeg_denoise','轻度降噪','bool',null],
  ]],
  ['识别队列', [
    ['queue_mode','处理模式','select','切换需重启容器',['durable','realtime']],
    ['queue_max_items','队列上限（条）','number','10-10000'],
    ['queue_max_mb','磁盘容量上限 (MB)','number','1-1024'],
    ['queue_max_attempts','最大重试次数','number','0=无限'],
    ['asr_max_queue_age','实时模式最长等待 (s)','number','0=不限'],
    ['asr_merge_gap_sec','段合并间隔 (s)','range','0 关闭，摊薄每请求固定开销'],
    ['asr_merge_max_sec','合并块上限 (s)','number','10-120'],
  ]],
  ['声纹标注', [
    ['speaker_enabled','启用声纹识别与标注','bool','需 GCP 服务在转写响应里返回 speaker'],
    ['save_segment_audio','保存语音段用于注册','bool','标注成员时回送该段音频到 GCP 注册'],
    ['segment_audio_max','段音频保留上限（条）','number','1-2000，按数量滚动清理'],
  ]],
  ['转发到聊天室', [
    ['push_chat_enabled','启用转发推送','bool','识别通过的每句文字实时推送到导航站聊天室（仅在线可见，不存历史）。⚠ 公共 MQTT 上任何知道房间名的人都能看到，勿转发家庭隐私对话'],
    ['push_chat_room','聊天室名称','text','与导航站聊天室输入的房间名一致（默认：悠悠的聊天室）；中文会逐字替换为 -，房间名越通用越容易被别人撞上'],
    ['push_chat_nick','推送昵称','text','聊天室里显示的发件人名称'],
    ['push_chat_broker','MQTT 服务地址','text','与聊天室页面一致，一般不用改；长期使用建议自建带认证的 broker'],
  ]],
  ['过滤与时段', [
    ['filter_noise_text','过滤语气词/幻觉短词','bool',null],
    ['filter_ignore_words','噪音词黑名单','text','逗号分隔'],
    ['save_rejected_audio','保存被过滤音频（调试）','bool',null],
    ['asr_schedule_enabled','只在指定时段识别','bool',null],
    ['asr_start_time','开始时间','text','HH:MM，按容器本地时间'],
    ['asr_end_time','结束时间','text','HH:MM，支持跨午夜'],
  ]],
];

function fieldHTML(name, label, type, hint, options, val) {
  let control = '';
  const id = 'f-'+name;
  if (type === 'bool') {
    control = `<label class="check"><input type="checkbox" id="${id}" ${val?'checked':''}> 启用</label>`;
  } else if (type === 'select') {
    control = `<select id="${id}">${options.map(o=>`<option value="${esc(o)}" ${String(val)===o?'selected':''}>${esc(o)}</option>`).join('')}</select>`;
  } else if (type === 'range') {
    const min = name==='vad_mode'?0 : name==='vad_rms_dbfs'?-80 : name==='asr_merge_gap_sec'?0 : 0;
    const max = name==='vad_mode'?3 : name==='vad_rms_dbfs'?-10 : name==='asr_merge_gap_sec'?10 : 1;
    const step = (name==='vad_mode'||name==='vad_rms_dbfs')?1:(name==='asr_merge_gap_sec'?0.5:0.1);
    control = `<div style="display:flex;align-items:center;gap:10px"><input type="range" id="${id}" min="${min}" max="${max}" step="${step}" value="${esc(val)}"><b id="${id}-v" style="min-width:48px;text-align:right;font-variant-numeric:tabular-nums">${esc(val)}</b></div>`;
  } else {
    control = `<input type="${type}" id="${id}" value="${esc(val)}">`;
  }
  return `<div class="field"><label>${esc(label)}</label>${control}${hint?`<div class="hint">${esc(hint)}</div>`:''}</div>`;
}

function renderSettings(d) {
  settingsCache = d;
  const v = d.values || {};
  const pwSet = !!v.access_password_set;
  let html = `<div class="group"><h3>访问口令</h3><div class="field"><label>状态</label><div class="vad-row"><span>${pwSet ? '已启用访问口令' : '未启用访问口令'}</span>${pwSet ? '<button class="btn sm danger" id="clear-password">清除口令</button>' : ''}<b class="${d.engine_ready ? 'ok' : 'warn'}">${d.engine_ready ? '引擎已就绪' : '引擎未就绪'}</b></div></div></div>`;
  for (const [group, fields] of FIELDS) {
    html += `<div class="group"><h3>${esc(group)}</h3>`;
    for (const f of fields) html += fieldHTML(f[0], f[1], f[2], f[3], f[4], v[f[0]]);
    html += '</div>';
  }
  $('settings-form').innerHTML = html;
  const clearBtn = $('clear-password');
  if (clearBtn) clearBtn.onclick = async () => {
    if (!confirm('确定清除访问口令？清除后任何人都可以直接访问。')) return;
    try {
      await api('/api/settings', {method:'POST', body:JSON.stringify({access_password:'', clear_access_password:true})});
      toast('访问口令已清除');
      renderSettings(await api('/api/settings'));
    } catch(e) { toast('清除失败'); }
  };
  $('settings-form').querySelectorAll('input[type=range]').forEach(el=>{
    el.addEventListener('input', ()=>{
      const b=$(el.id+'-v'); if(b) b.textContent = el.value;
      // two-way sync between drawer field and quick slider for the same setting
      if (el.id === 'f-vad_rms_dbfs') {
        $('live_rms').value = el.value; syncThresholdLabel();
      }
    });
  });
  injectRtspHistory();
}

// RTSP address history: dropdown + delete, backed by /api/rtsp-history.
function injectRtspHistory() {
  const input = $('f-rtsp_url');
  if (!input) return;
  const field = input.closest('.field');
  if (!field || $('rtsp-hist-row')) return;
  const row = document.createElement('div');
  row.id = 'rtsp-hist-row';
  row.className = 'rtsp-hist-row';
  row.innerHTML = `<select id="rtsp-hist-select"><option value="">最近使用的地址…</option></select><button class="btn sm danger" id="rtsp-hist-del" title="删除选中的历史地址">删除</button>`;
  field.appendChild(row);
  $('rtsp-hist-select').onchange = e => { if (e.target.value) { input.value = e.target.value; e.target.value=''; } };
  $('rtsp-hist-del').onclick = deleteRtspHistory;
  loadRtspHistory();
}

async function loadRtspHistory() {
  try {
    const d = await api('/api/rtsp-history');
    const items = d.items || [];
    // settings drawer dropdown
    const sel = $('rtsp-hist-select');
    if (sel) sel.innerHTML = '<option value="">最近使用的地址…</option>' +
      items.map(u=>`<option value="${esc(u)}">${esc(u)}</option>`).join('');
    // dashboard stream switcher
    const sw = $('rtsp-switch');
    if (sw) {
      const cur = (settingsCache?.values?.rtsp_url) || $('rtsp-url')?.textContent?.trim() || '';
      // ensure current URL is present in the list
      const list = cur && !items.includes(cur) ? [cur, ...items] : items;
      sw.innerHTML = list.length
        ? list.map(u=>`<option value="${esc(u)}" ${u===cur?'selected':''}>${esc(u)}</option>`).join('')
        : '<option value="">暂无可用地址</option>';
    }
  } catch(e) {}
}

async function switchStream() {
  const url = $('rtsp-switch').value;
  if (!url) return;
  try {
    await api('/api/settings', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({rtsp_url:url})});
    // keep settings drawer field in sync
    const f = $('f-rtsp_url'); if (f) f.value = url;
    toast('音频流已切换，正在重连');
    fetchHealth();
    loadRtspHistory();
  } catch(e) { toast('切换失败'); }
}

async function deleteRtspHistory() {
  const sel = $('rtsp-hist-select');
  if (!sel || !sel.value) { toast('请先在下拉框选择要删除的地址'); return; }
  const url = sel.value;
  if (!confirm('确定删除这条历史地址？\n\n'+url)) return;
  try {
    await api('/api/rtsp-history?url='+encodeURIComponent(url), {method:'DELETE'});
    await loadRtspHistory();
    toast('已删除历史地址');
  } catch(e) { toast('删除失败：'+(e.message||'未知错误')); }
}

async function openSettings() {
  $('drawer').classList.add('show'); $('drawer-mask').classList.add('show');
  try { renderSettings(await api('/api/settings')); } catch(e) { toast('加载设置失败'); }
}
function closeSettings() { $('drawer').classList.remove('show'); $('drawer-mask').classList.remove('show'); }

async function saveSettings() {
  const patch = {};
  for (const [,fields] of FIELDS) for (const f of fields) {
    const el = $('f-'+f[0]); if (!el) continue;
    patch[f[0]] = f[2] === 'bool' ? el.checked : el.value;
  }
  try {
    const r = await api('/api/settings', {method:'POST', body:JSON.stringify(patch)});
    if ((r.changed||[]).includes('access_password')) {
      toast('访问口令已更新，请重新登录');
      setTimeout(()=>{ location.href = '/login'; }, 800);
      return;
    }
    toast(r.changed.length ? '已保存并应用 '+r.changed.length+' 项' : '设置无变化');
    closeSettings(); fetchHealth();
  } catch(e) { toast('保存失败：'+e.message); }
}

// ---------- logs ----------
// Logs are rendered both in the full-screen panel and in the inline home card.
// The inline card polls continuously so the log is always live on the dashboard.
function openLogs() { $('log-panel').classList.add('show'); $('log-mask').classList.add('show'); fetchLogs(true); }
function closeLogs() { $('log-panel').classList.remove('show'); $('log-mask').classList.remove('show'); }

async function fetchLogs(reset=false) {
  if (document.hidden && !reset) return; // 页面在后台时暂停轮询
  if (logPaused && !reset) return;
  if (reset) { logAfter = 0; $('log-body').innerHTML=''; $('inline-log-body').innerHTML=''; }
  try {
    const d = await api(`/api/logs?after=${logAfter}&limit=500`);
    if (d.items && d.items.length) {
      for (const it of d.items) {
        const line = logLine(it);
        $('log-body').insertAdjacentHTML('beforeend', line);
        $('inline-log-body').insertAdjacentHTML('beforeend', line);
      }
      logAfter = d.last_id;
      // Bound both buffers so long-running sessions stay lightweight.
      // Trimming from the front keeps chronological order intact.
      const ib = $('inline-log-body');
      while (ib.children.length > 400) ib.removeChild(ib.firstChild);
      const b = $('log-body');
      while (b.children.length > 1000) b.removeChild(b.firstChild);
      ib.scrollTop = ib.scrollHeight;
      b.scrollTop = b.scrollHeight;
      applyLogFilter();
    }
  } catch(e) {}
}

function logLine(e) {
  const msg = esc(e.message), full = esc(e.time+' '+e.level+' '+e.message);
  return `<div class="log-line" data-level="${esc(e.level)}" data-msg="${esc(e.message)}" title="${full}"><span class="t">${esc(e.time)}</span><span class="lv ${esc(e.level)}">${esc(e.level)}</span><span class="msg">${msg}</span></div>`;
}
function applyLogFilter() {
  const lv = $('log-level').value, kw = $('log-search').value.toLowerCase();
  $('log-body').querySelectorAll('.log-line').forEach(el=>{
    const ok = (!lv || el.dataset.level === lv) && (!kw || el.dataset.msg.toLowerCase().includes(kw));
    el.style.display = ok ? '' : 'none';
  });
  const ilv = $('inline-log-level').value;
  $('inline-log-body').querySelectorAll('.log-line').forEach(el=>{
    el.style.display = (!ilv || el.dataset.level === ilv) ? '' : 'none';
  });
}

function init() {
  connectWS(); fetchHealth(); loadHistory();
  if (SPEAKER_ON) loadSpeakerNames();
  fetchLogs(true);
  // sync the quick threshold slider + stream switcher from persisted settings
  api('/api/settings').then(d=>{
    settingsCache = d;
    const v = d.values?.vad_rms_dbfs;
    if (v != null) { $('live_rms').value = String(clamp(Math.round(v), RMS_MIN, RMS_MAX)); syncThresholdLabel(); }
    loadRtspHistory();
  }).catch(()=>{});
  initThresholdDrag();
  $('rtsp-switch').addEventListener('change', switchStream);
  $('rtsp-switch-edit').onclick = openSettings;
  syncThresholdMarker();
  setInterval(fetchHealth, 30000); // health 轮询降频：30s 一次（页面隐藏时跳过）
  setInterval(fetchLogs, 3000);   // 日志轮询降频：1.5s→3s（页面隐藏时跳过）
  $('listen-btn').onclick = toggleListen;
  $('asr-toggle').onclick = toggleASR;
  $('stream-toggle').onclick = toggleStream;
  $('open-settings').onclick = openSettings;
  $('close-settings').onclick = closeSettings;
  $('cancel-settings').onclick = closeSettings;
  $('drawer-mask').onclick = closeSettings;
  $('save-settings').onclick = saveSettings;
  $('open-logs').onclick = openLogs;
  $('log-close').onclick = closeLogs;
  $('log-mask').onclick = closeLogs;
  $('log-pause').onclick = () => { logPaused=!logPaused; $('log-pause').textContent = logPaused?'继续':'暂停'; };
  $('log-clear').onclick = async () => { await api('/api/logs',{method:'DELETE'}); $('log-body').innerHTML=''; $('inline-log-body').innerHTML=''; logAfter=0; };
  $('log-level').onchange = applyLogFilter;
  $('log-search').oninput = applyLogFilter;
  $('inline-log-level').onchange = applyLogFilter;
  $('history-prev').onclick = () => { if (historyPage > 1) { historyPage--; loadHistory(); } };
  $('history-next').onclick = () => { historyPage++; loadHistory(); };
  $('history-clear').onclick = clearHistory;
  let st; $('search').oninput = e => { clearTimeout(st); st=setTimeout(()=>{ historyKeyword=e.target.value; loadHistory(true); }, 350); };
  if (location.hash === '#settings') openSettings();
  if (location.hash === '#logs') openLogs();
}
init();
