'use strict';

(function () {
  const $ = (id) => document.getElementById(id);
  const BASE = document.body.dataset.base || '';
  const MAX_FILE = Number(document.body.dataset.maxFile) || 0;
  const MAX_DURATION = Number(document.body.dataset.maxDuration) || 0;
  const PREFS_KEY = 'yt-dlp-web:prefs:v1';
  const LANG_COOKIE = 'ytdlpweb_lang';
  const DEFAULT_HEIGHTS = [2160, 1440, 1080, 720, 480, 360];
  const HEIGHT_NAMES = { 4320: '8K', 2160: '4K', 1440: '2K', 1080: 'Full HD', 720: 'HD' };

  // ---------- translation ----------
  // Texts are written in English and translated with the catalog the server
  // puts into the page (web/lang/<code>.json, shared with the server).
  // {name} inserts an argument; {name|one|other} picks the plural form for
  // its number (Russian has three forms: one|few|many).

  const LANG = document.documentElement.lang || 'en';
  const CATALOG = (() => {
    try { return JSON.parse($('i18n').textContent) || {}; } catch (e) { return {}; }
  })();
  const COMMA = LANG === 'ru'; // decimal comma

  // N marks a text that is translated later, where it is shown.
  const N = (text) => text;

  function pluralIndex(n) {
    if (LANG === 'ru') {
      const a = Math.abs(n);
      if (!Number.isInteger(a)) return 1;
      if (a % 10 === 1 && a % 100 !== 11) return 0;
      if (a % 10 >= 2 && a % 10 <= 4 && (a % 100 < 12 || a % 100 > 14)) return 1;
      return 2;
    }
    return n === 1 ? 0 : 1;
  }

  function t(text, args) {
    const s = Object.prototype.hasOwnProperty.call(CATALOG, text) && CATALOG[text] ? CATALOG[text] : text;
    return s.replace(/\{(\w+)(?:\|([^}]*))?\}/g, (whole, name, forms) => {
      if (!args || !(name in args)) return whole;
      if (forms === undefined) return String(args[name]);
      const list = forms.split('|');
      return list[Math.min(pluralIndex(Number(args[name])), list.length - 1)];
    });
  }

  // Builds DOM nodes. Text always goes through textContent, never innerHTML.
  function el(tag, props, children) {
    const e = document.createElement(tag);
    if (props) {
      for (const [k, v] of Object.entries(props)) {
        if (v === undefined || v === null || v === false) continue;
        if (k === 'class') e.className = v;
        else if (k === 'text') e.textContent = v;
        else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
        else e.setAttribute(k, v === true ? '' : String(v));
      }
    }
    if (children) for (const c of children) if (c != null) e.append(c);
    return e;
  }

  // ---------- formatting ----------

  const UNITS = [N('B'), N('KB'), N('MB'), N('GB'), N('TB')];

  function fmtBytes(n) {
    if (!(n > 0)) return '';
    let i = 0;
    while (n >= 1024 && i < UNITS.length - 1) { n /= 1024; i++; }
    const num = i === 0 || n >= 10 ? String(Math.round(n)) : n.toFixed(1);
    return (COMMA ? num.replace('.', ',') : num) + ' ' + t(UNITS[i]);
  }

  const zeroBytes = () => '0 ' + t('B');

  // sentence makes "the server is busy" read "The server is busy."
  const sentence = (s) => s.charAt(0).toUpperCase() + s.slice(1) + (/[.!?…]$/.test(s) ? '' : '.');

  function fmtClock(sec) {
    sec = Math.max(0, Math.round(sec));
    const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
    const pad = (x) => String(x).padStart(2, '0');
    return h ? `${h}:${pad(m)}:${pad(s)}` : `${m}:${pad(s)}`;
  }

  function fmtLeft(sec) {
    if (sec >= 2 * 3600) return t('in {n} hours', { n: Math.round(sec / 3600) });
    if (sec >= 3600) return t('in an hour');
    if (sec >= 120) return t('in {n} minutes', { n: Math.round(sec / 60) });
    return t('in a minute');
  }

  function parseClock(s) {
    s = (s || '').trim();
    if (!/^\d+(:\d{1,2}){0,2}(\.\d+)?$/.test(s)) return null;
    return s.split(':').reduce((acc, p) => acc * 60 + Number(p), 0);
  }

  function codecName(c) {
    c = (c || '').toLowerCase();
    if (!c || c === 'none') return '';
    if (c.startsWith('avc') || c.startsWith('h264')) return 'H.264';
    if (c.startsWith('hev') || c.startsWith('hvc') || c.startsWith('h265')) return 'H.265';
    if (c.startsWith('av01')) return 'AV1';
    if (c.startsWith('vp09') || c.startsWith('vp9')) return 'VP9';
    if (c.startsWith('vp8')) return 'VP8';
    if (c.startsWith('mp4a') || c === 'aac') return 'AAC';
    if (c === 'opus') return 'Opus';
    if (c === 'mp3') return 'MP3';
    return c.split('.')[0];
  }

  const heightLabel = (h) => (HEIGHT_NAMES[h] ? `${h}p (${HEIGHT_NAMES[h]})` : `${h}p`);

  // ---------- API ----------

  async function api(path, options) {
    const res = await fetch(BASE + path, Object.assign({ cache: 'no-store', credentials: 'same-origin' }, options));
    const text = await res.text();
    let data = null;
    if (text) {
      try { data = JSON.parse(text); } catch (e) { /* not JSON */ }
    }
    if (!res.ok) {
      const msg = data && data.error ? data.error
        : res.status === 403 ? t('Access denied. Check that you opened the full link you were given.')
          : t('Server error ({status})', { status: res.status });
      const err = new Error(msg);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  function post(path, payload, signal) {
    return api(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload || {}),
      signal,
    });
  }

  // ---------- form state ----------

  const form = $('form');
  const urlIn = $('url');
  const goBtn = $('go');
  let probe = null; // result of /api/probe for probedURL
  let probedURL = '';
  let probeSeq = 0;
  let probeCtl = null;
  let probeTimer = 0;
  let blocked = false; // the probe says this link can't be downloaded
  let prefQuality = '1080';
  let itemIdx = 0; // the chosen item of a post with several (Instagram)

  // media is the video the choices are about: the link's, or the chosen item of a post.
  const media = () => (probe && probe.items ? probe.items[itemIdx] : probe);
  const hasMedia = (m) => m.video_formats.length + m.audio_formats.length > 0;

  function setStatus(text, kind) {
    const s = $('status');
    s.textContent = text || '';
    s.className = 'status' + (kind ? ' ' + kind : '');
  }

  function setFormMsg(text, kind) {
    const s = $('form-msg');
    s.textContent = text || '';
    s.className = 'status' + (kind ? ' ' + kind : '');
  }

  const mode = () => form.querySelector('input[name=mode]:checked').value;

  function setSelect(sel, value) {
    if (value != null && Array.from(sel.options).some((o) => o.value === value)) sel.value = value;
  }

  function loadPrefs() {
    try { return JSON.parse(localStorage.getItem(PREFS_KEY) || '{}') || {}; } catch (e) { return {}; }
  }

  function savePrefs() {
    const p = {
      mode: mode(), quality: prefQuality, container: $('container').value, afmt: $('afmt').value,
      aq: $('aq').value, meta: $('o-meta').checked, thumb: $('o-thumb').checked, sb: $('o-sb').checked,
    };
    try { localStorage.setItem(PREFS_KEY, JSON.stringify(p)); } catch (e) { /* storage disabled */ }
  }

  function applyPrefs() {
    const p = loadPrefs();
    if (p.mode === 'audio' || p.mode === 'video') form.querySelector(`input[name=mode][value=${p.mode}]`).checked = true;
    if (typeof p.quality === 'string') prefQuality = p.quality;
    setSelect($('container'), p.container);
    setSelect($('afmt'), p.afmt);
    setSelect($('aq'), p.aq);
    if (typeof p.meta === 'boolean') $('o-meta').checked = p.meta;
    if (typeof p.thumb === 'boolean') $('o-thumb').checked = p.thumb;
    if (typeof p.sb === 'boolean') $('o-sb').checked = p.sb;
  }

  // ---------- option lists ----------

  function fillQuality(heights) {
    const sel = $('quality');
    const list = heights && heights.length ? heights : DEFAULT_HEIGHTS;
    sel.replaceChildren(
      el('option', { value: 'best', text: t('Best available') }),
      ...list.map((h) => el('option', { value: String(h), text: heightLabel(h) })));
    let pick = 'best';
    if (prefQuality !== 'best') {
      const want = Number(prefQuality) || 1080;
      const fit = list.filter((h) => h <= want);
      pick = String(fit.length ? Math.max(...fit) : Math.min(...list));
    }
    sel.value = pick;
  }

  function fillTracks(tracks) {
    const sel = $('lang');
    const keep = sel.value;
    sel.replaceChildren(
      el('option', { value: '', text: t('Default (original)') }),
      ...tracks.map((tk) => {
        const orig = tk.original && !/original/i.test(tk.label) ? ' — ' + t('original') : '';
        return el('option', { value: tk.lang, text: `${tk.label}${orig} (${tk.lang})` });
      }));
    setSelect(sel, keep);
    $('lang-hint').textContent = !probe ? t('Paste a link to see which audio tracks it has.')
      : tracks.length > 1 ? t('This video has {n} audio tracks.', { n: tracks.length })
        : t('This video has a single audio track.');
  }

  function fillSubs(subs, autos) {
    const box = $('subs-list');
    box.replaceChildren();
    if (!subs.length) {
      box.append(el('div', {
        class: 'hint',
        text: probe ? t('No uploaded subtitles for this video.') : t('Paste a link to see which subtitles it has.'),
      }));
    }
    for (const s of subs) {
      box.append(el('label', { class: 'check' }, [
        el('input', { type: 'checkbox', class: 'sub-cb', value: s.code }),
        el('span', { text: `${s.name || s.code} (${s.code})` }),
      ]));
    }
    const auto = $('auto-sub');
    auto.replaceChildren(
      el('option', { value: '', text: autos.length ? t('None') : t('None available') }),
      ...autos.map((s) => el('option', { value: s.code, text: `${s.name || s.code} (${s.code})` })));
    auto.disabled = !autos.length;
  }

  function videoLabel(f) {
    const bits = [`${f.res ? f.res + 'p' : '?'}${f.fps > 30 ? Math.round(f.fps) : ''}`, codecName(f.vcodec) || '?', f.ext];
    if (f.hdr && f.hdr !== 'SDR') bits.push(f.hdr);
    if (f.has_audio) bits.push(t('with audio'));
    if (f.size) bits.push((f.size_approx ? '≈' : '') + fmtBytes(f.size));
    else if (f.tbr) bits.push(t('{n} kbps', { n: Math.round(f.tbr) }));
    if ((f.protocol || '').startsWith('m3u8')) bits.push('HLS');
    return `${bits.join(' · ')}  [${f.id}]`;
  }

  function audioLabel(f) {
    const bits = [codecName(f.acodec) || t('audio'), f.ext];
    if (f.abr) bits.push(t('{n} kbps', { n: Math.round(f.abr) }));
    if (f.channels > 2) bits.push(t('{n} ch', { n: f.channels }));
    if (/\bdrc\b/i.test(f.note || '') || /-drc$/i.test(f.id)) bits.push('DRC');
    if (f.size) bits.push((f.size_approx ? '≈' : '') + fmtBytes(f.size));
    if ((f.protocol || '').startsWith('m3u8')) bits.push('HLS');
    return `${bits.join(' · ')}  [${f.id}]`;
  }

  function fillExpert(videos, audios, tracks) {
    $('xvideo').replaceChildren(
      el('option', { value: '', text: t('Automatic') }),
      ...videos.map((f) => el('option', { value: f.id, text: videoLabel(f) })));
    const names = Object.fromEntries(tracks.map((tk) => [tk.lang, tk.label]));
    const groups = new Map();
    for (const f of audios) {
      const key = f.language || '';
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key).push(f);
    }
    const opts = [el('option', { value: '', text: t('Automatic') }), el('option', { value: 'none', text: t('No audio') })];
    if (groups.size > 1) {
      for (const [lang, list] of groups) {
        const label = lang ? `${names[lang] || lang} (${lang})` : t('Unknown language');
        opts.push(el('optgroup', { label }, list.map((f) => el('option', { value: f.id, text: audioLabel(f) }))));
      }
    } else {
      for (const f of audios) opts.push(el('option', { value: f.id, text: audioLabel(f) }));
    }
    $('xaudio').replaceChildren(...opts);
  }

  // Shows the controls that apply to the current mode.
  function syncMode() {
    const audio = mode() === 'audio';
    $('video-opts').hidden = audio;
    $('audio-opts').hidden = !audio;
    $('subs-section').hidden = audio;
    $('xvideo-field').hidden = audio;
    const xa = $('xaudio');
    const noAudio = xa.querySelector('option[value=none]');
    if (noAudio) {
      noAudio.disabled = audio;
      if (audio && xa.value === 'none') xa.value = '';
    }
    const af = $('afmt').value;
    $('aq-field').hidden = !(af === 'mp3' || af === 'm4a' || af === 'opus');
    $('quality').disabled = !audio && !!$('xvideo').value;
    $('lang').disabled = $('lang').options.length < 2 || (xa.value !== '' && xa.value !== 'none');
    goBtn.textContent = audio ? t('Download audio') : t('Download video');
    updateEstimate();
  }

  // ---------- size estimate ----------

  const rankMp4 = (c) => (/^(avc|h264)/.test(c) ? 0 : /^vp0?9/.test(c) ? 1 : /^av01/.test(c) ? 2 : 3);
  const rankMkv = (c) => (/^av01/.test(c) ? 0 : /^vp0?9/.test(c) ? 1 : /^(avc|h264)/.test(c) ? 2 : 3);
  const isAac = (f) => /^(mp4a|aac)/.test(f.acodec || '');

  function bytesOf(f, dur) {
    if (!f) return 0;
    if (f.size) return f.size;
    const kbps = f.tbr || f.abr || 0;
    return dur * kbps * 125;
  }

  // Mirrors the server's yt-dlp sort order closely enough for an estimate:
  // resolution, codec preference (MP4) or frame rate first (MKV), and
  // streams with a known size (https) before HLS ones.
  function pickVideo(vids, height, container) {
    const list = vids.filter((f) => f.res > 0);
    if (!list.length) return null;
    const ress = [...new Set(list.map((f) => f.res))].sort((a, b) => b - a);
    const target = !height ? ress[0] : (ress.find((r) => r <= height) || ress[ress.length - 1]);
    const mp4 = container === 'mp4';
    return list.filter((f) => f.res === target).sort((a, b) =>
      (Number(!!a.has_audio) - Number(!!b.has_audio))
      || (mp4 ? rankMp4(a.vcodec || '') - rankMp4(b.vcodec || '') : 0)
      || ((b.fps || 0) - (a.fps || 0))
      || (mp4 ? 0 : rankMkv(a.vcodec || '') - rankMkv(b.vcodec || ''))
      || (Number(!!b.size) - Number(!!a.size))
      || ((b.size || 0) - (a.size || 0))
      || ((b.tbr || 0) - (a.tbr || 0)))[0];
  }

  function pickAudio(auds, lang, preferAac) {
    let list = auds.filter((f) => !lang || f.language === lang);
    if (!list.length) list = auds;
    return list.slice().sort((a, b) =>
      (preferAac ? Number(isAac(b)) - Number(isAac(a)) : 0) || ((b.abr || 0) - (a.abr || 0)))[0] || null;
  }

  function estimateBytes() {
    const m = media();
    if (!m || probe.is_playlist) return 0;
    const dur = m.duration || 0;
    const vids = m.video_formats || [];
    const auds = m.audio_formats || [];
    const original = (m.audio_tracks || []).find((tk) => tk.original);
    const lang = $('lang').value || (original ? original.lang : '');
    const xa = $('xaudio').value;
    const byId = (list, id) => list.find((f) => f.id === id) || null;
    let total;
    if (mode() === 'audio') {
      const af = $('afmt').value;
      const aq = $('aq').value;
      if (af === 'mp3') total = dur * (aq === 'best' ? 245 : Number(aq)) * 125;
      else if (af === 'wav') total = dur * 1411 * 125;
      else if (af === 'flac') total = dur * 800 * 125;
      else total = bytesOf(xa ? byId(auds, xa) : pickAudio(auds, lang, af === 'm4a'), dur);
    } else {
      const container = $('container').value;
      const q = $('quality').value;
      const xv = $('xvideo').value;
      const v = xv ? byId(vids, xv) : pickVideo(vids, q === 'best' ? 0 : Number(q), container);
      total = bytesOf(v, dur);
      if (v && !v.has_audio && xa !== 'none') {
        total += bytesOf(xa ? byId(auds, xa) : pickAudio(auds, lang, container === 'mp4'), dur);
      }
    }
    const s = parseClock($('t-start').value);
    const e = parseClock($('t-end').value);
    if (dur > 0 && (s !== null || e !== null)) {
      total *= Math.max(0, Math.min(1, ((e ?? dur) - (s ?? 0)) / dur));
    }
    return total;
  }

  function updateEstimate() {
    const box = $('estimate');
    const est = estimateBytes();
    if (!(est > 0)) {
      box.textContent = '';
      box.className = 'hint';
      return;
    }
    const tooBig = MAX_FILE > 0 && est > MAX_FILE;
    box.textContent = tooBig
      ? t('Estimated size: about {size}. That is more than this server allows ({max}); pick a lower quality.',
        { size: fmtBytes(est), max: fmtBytes(MAX_FILE) })
      : t('Estimated size: about {size}', { size: fmtBytes(est) });
    box.className = 'hint' + (tooBig ? ' warn' : '');
  }

  // ---------- probing (title, formats, tracks) ----------

  function looksLikeLink(s) {
    if (!s || /\s/.test(s)) return false;
    try {
      const u = new URL(/^[a-z][a-z0-9+.-]*:\/\//i.test(s) ? s : 'https://' + s);
      return (u.protocol === 'https:' || u.protocol === 'http:') && u.hostname.includes('.');
    } catch (e) {
      return false;
    }
  }

  function scheduleProbe(delay) {
    clearTimeout(probeTimer);
    probeTimer = setTimeout(runProbe, delay);
  }

  async function runProbe() {
    let u = urlIn.value.trim();
    // Shared text like "Look at this https://youtu.be/x" -> just the link.
    const embedded = /\s/.test(u) && u.match(/https?:\/\/\S+/i);
    if (embedded) {
      u = embedded[0];
      urlIn.value = u;
    }
    if (u === probedURL) return;
    probedURL = u;
    if (probeCtl) probeCtl.abort();
    probeCtl = null;
    probe = null;
    renderProbe();
    setFormMsg('');
    if (!u) {
      setStatus('');
      return;
    }
    if (!looksLikeLink(u)) {
      setStatus(t('That doesn’t look like a link yet.'), 'error');
      return;
    }
    const seq = ++probeSeq;
    const ctl = new AbortController();
    probeCtl = ctl;
    setStatus(t('Looking up the video…'), 'busy');
    try {
      const info = await post('/api/probe', { url: u }, ctl.signal);
      if (seq !== probeSeq) return;
      probe = info;
      renderProbe();
    } catch (e) {
      if (seq !== probeSeq || e.name === 'AbortError') return;
      // After a hiccup of the server or the site (5xx) the download may still
      // work; 4xx means the link itself can't be downloaded.
      setStatus(e.status >= 500 ? t('{error} You can still try to download it.', { error: sentence(e.message) }) : e.message, 'error');
    } finally {
      if (seq === probeSeq) probeCtl = null;
    }
  }

  function showThumb(src) {
    const img = $('thumb');
    if (src) {
      img.src = src;
      img.hidden = false;
    } else {
      img.removeAttribute('src');
      img.hidden = true;
    }
  }

  // fillItems offers the items of a post with several (an Instagram carousel).
  function fillItems(info) {
    const field = $('item-field');
    const sel = $('item');
    field.hidden = !(info && info.items);
    if (field.hidden) {
      sel.replaceChildren();
      return;
    }
    sel.replaceChildren(...info.items.map((it, i) => {
      let text;
      if (it.video_formats.length) {
        text = it.duration ? t('{n}. Video, {time}', { n: it.index, time: fmtClock(it.duration) }) : t('{n}. Video', { n: it.index });
      } else if (it.audio_formats.length) {
        text = t('{n}. Sound only', { n: it.index });
      } else {
        text = t('{n}. Photo, can’t be downloaded', { n: it.index });
      }
      return el('option', { value: String(i), text, disabled: !hasMedia(it) });
    }));
    sel.value = String(itemIdx);
  }

  // renderMedia fills the choices for the current video (see media).
  function renderMedia() {
    const m = media();
    fillQuality(m ? m.heights : []);
    fillTracks(m ? m.audio_tracks : []);
    fillSubs(m ? m.subtitles : [], m ? m.auto_captions : []);
    fillExpert(m ? m.video_formats : [], m ? m.audio_formats : [], m ? m.audio_tracks : []);
    // SponsorBlock only knows YouTube videos.
    $('o-sb').disabled = !!(probe && probe.site) && !probe.site.startsWith('youtube');
    if (!blocked) setStatus('');
    if (m && !m.video_formats.length && m.audio_formats.length) {
      // A TikTok slideshow and the like: there is only sound.
      form.querySelector('input[name=mode][value=audio]').checked = true;
      setStatus(t('This has no video, only sound.'));
    }
    syncMode();
  }

  function renderProbe() {
    const info = probe;
    $('preview').hidden = !info;
    blocked = false;
    itemIdx = info && info.items ? Math.max(0, info.items.findIndex(hasMedia)) : 0;
    fillItems(info);
    if (info) {
      $('p-title').textContent = info.title || info.id || t('Untitled');
      const meta = [];
      if (info.uploader) meta.push(info.uploader);
      if (info.duration) meta.push(fmtClock(info.duration));
      if (info.is_playlist) {
        meta.push(info.playlist_count ? t('playlist, {n} {n|video|videos}', { n: info.playlist_count }) : t('playlist'));
      }
      if (info.items) meta.push(t('{n} {n|item|items} in the post', { n: info.items.length }));
      $('p-meta').textContent = meta.join(' · ');
      showThumb(info.items ? media().thumbnail || info.thumbnail : info.thumbnail);
      let warn = '';
      if (info.is_playlist) warn = t('This is a playlist or channel link. Open one video and copy its link instead.');
      else if (info.is_live) warn = t('This is a live stream. It can be downloaded after the broadcast has ended.');
      else if (info.is_upcoming) warn = t('This video has not been released yet.');
      else if (MAX_DURATION && info.duration > MAX_DURATION) {
        warn = t('This video is longer than this server allows ({time}).', { time: fmtClock(MAX_DURATION) });
      }
      blocked = !!warn;
      setStatus(warn, warn ? 'error' : '');
    }
    goBtn.disabled = blocked;
    renderMedia();
  }

  // ---------- submit ----------

  form.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const u = urlIn.value.trim();
    if (!u) {
      setFormMsg(t('Paste a video link first.'), 'error');
      urlIn.focus();
      return;
    }
    if (blocked) return;
    const audio = mode() === 'audio';
    const xa = $('xaudio').value;
    const payload = {
      url: u,
      title: probe && probedURL === u ? (probe.title || '') : '',
      mode: audio ? 'audio' : 'video',
      quality: $('quality').value,
      container: $('container').value,
      audio_format: $('afmt').value,
      audio_quality: $('aq').value,
      audio_lang: $('lang').disabled ? '' : $('lang').value,
      video_format_id: audio ? '' : $('xvideo').value,
      audio_format_id: audio && xa === 'none' ? '' : xa,
      subtitles: audio ? [] : Array.from(document.querySelectorAll('.sub-cb:checked'), (c) => c.value),
      auto_subtitle: audio ? '' : $('auto-sub').value,
      trim_start: $('t-start').value.trim(),
      trim_end: $('t-end').value.trim(),
      embed_metadata: $('o-meta').checked,
      embed_thumbnail: $('o-thumb').checked,
      sponsorblock: $('o-sb').checked && !$('o-sb').disabled,
      item: probe && probe.items && probedURL === u ? probe.items[itemIdx].index : 0,
    };
    goBtn.disabled = true;
    setFormMsg(t('Adding…'), 'busy');
    try {
      await post('/api/jobs', payload);
      setFormMsg(t('Added. Progress is shown under “Your downloads”.'), 'ok');
      savePrefs();
      refreshJobs();
    } catch (e) {
      setFormMsg(e.message, 'error');
    } finally {
      goBtn.disabled = blocked;
    }
  });

  // ---------- job list ----------

  const jobsBox = $('jobs');
  const nodes = new Map();
  let pollTimer = 0;
  let inflight = false;
  let again = false;
  let anyActive = false;

  function statusText(j) {
    switch (j.status) {
      case 'queued':
        return j.queue_pos ? t('Waiting for a free slot (#{n} in line)…', { n: j.queue_pos }) : t('Waiting…');
      case 'running': {
        // The server sends the stage already translated.
        const stage = j.stage || t('Starting');
        if (!j.downloading) return stage + '…';
        const head = j.parts > 1 ? t('{stage} part {i} of {n}', { stage, i: Math.min(j.part || 1, j.parts), n: j.parts }) : stage;
        const bits = [head + (j.percent >= 0 ? ` — ${Math.floor(j.percent)}%` : '…')];
        if (j.total > 0) bits.push(t('{done} of {total}', { done: fmtBytes(j.downloaded) || zeroBytes(), total: fmtBytes(j.total) }));
        if (j.speed > 0) bits.push(t('{speed}/s', { speed: fmtBytes(j.speed) }));
        if (j.eta > 0) bits.push(t('{time} left', { time: fmtClock(j.eta) }));
        return bits.join(' · ');
      }
      case 'finished':
        return t('Ready · {size}', { size: fmtBytes(j.file_size) }) +
          (j.expires_in > 0 ? ' · ' + t('removed from the server {when}', { when: fmtLeft(j.expires_in) }) : '');
      case 'failed':
        return t('Failed: {error}', { error: j.error || t('unknown error') });
      case 'canceled':
        return t('Canceled');
      default:
        return j.status;
    }
  }

  async function jobAction(id, action, btn) {
    btn.disabled = true;
    try {
      await post(`/api/jobs/${id}/${action}`);
    } catch (e) {
      setFormMsg(e.message, 'error');
    } finally {
      btn.disabled = false;
      refreshJobs();
    }
  }

  async function loadLog(id, n) {
    try {
      const data = await api(`/api/jobs/${id}/log`);
      n.log.textContent = (data.lines || []).join('\n') || t('No output yet.');
      n.log.scrollTop = n.log.scrollHeight;
    } catch (e) {
      n.log.textContent = e.message;
    }
  }

  function makeJobNode(id) {
    const n = {};
    n.title = el('div', { class: 'job-title' });
    n.badge = el('div', { class: 'job-badge' });
    n.fill = el('div', { class: 'fill' });
    n.bar = el('div', { class: 'bar' }, [n.fill]);
    n.info = el('div', { class: 'job-info' });
    n.save = el('a', { class: 'btn save', download: '' });
    n.cancel = el('button', { type: 'button', class: 'btn small', text: t('Cancel') });
    n.remove = el('button', { type: 'button', class: 'btn small', text: t('Remove') });
    n.logBtn = el('button', { type: 'button', class: 'btn small subtle', text: t('Details') });
    n.log = el('pre', { class: 'log', hidden: true });
    n.cancel.addEventListener('click', () => jobAction(id, 'cancel', n.cancel));
    n.remove.addEventListener('click', () => jobAction(id, 'delete', n.remove));
    n.logBtn.addEventListener('click', () => {
      n.log.hidden = !n.log.hidden;
      n.logBtn.textContent = n.log.hidden ? t('Details') : t('Hide details');
      if (!n.log.hidden) loadLog(id, n);
    });
    n.root = el('div', { class: 'job' }, [
      el('div', { class: 'job-top' }, [n.title, n.badge]),
      n.bar,
      n.info,
      el('div', { class: 'job-actions' }, [n.save, n.cancel, n.remove, n.logBtn]),
      n.log,
    ]);
    return n;
  }

  function updateJobNode(n, j) {
    const running = j.status === 'running';
    const active = running || j.status === 'queued';
    n.root.dataset.status = j.status;
    n.title.textContent = j.title || j.file_name || j.url;
    n.title.title = j.url;
    n.badge.textContent = j.summary || '';
    n.bar.hidden = !active;
    const known = running && j.percent >= 0;
    n.bar.classList.toggle('indet', running && !known);
    n.fill.style.width = known ? `${j.percent.toFixed(1)}%` : '0%';
    n.info.textContent = statusText(j);
    const finished = j.status === 'finished';
    n.save.hidden = !finished;
    if (finished) {
      const href = `${BASE}/api/jobs/${j.id}/file`;
      if (n.save.getAttribute('href') !== href) n.save.setAttribute('href', href);
      n.save.textContent = '💾 ' + t('Save file ({size})', { size: fmtBytes(j.file_size) });
    }
    n.cancel.hidden = !active;
    n.remove.hidden = active;
    n.logBtn.hidden = j.status === 'queued';
    if (!n.log.hidden && (running || n.lastStatus !== j.status)) loadLog(j.id, n);
    n.lastStatus = j.status;
  }

  function renderJobs(jobs) {
    const seen = new Set();
    let active = false;
    let prev = null;
    for (const j of jobs) {
      seen.add(j.id);
      let n = nodes.get(j.id);
      if (!n) {
        n = makeJobNode(j.id);
        nodes.set(j.id, n);
      }
      updateJobNode(n, j);
      const want = prev ? prev.root.nextSibling : jobsBox.firstChild;
      if (n.root !== want) jobsBox.insertBefore(n.root, want);
      prev = n;
      if (j.status === 'queued' || j.status === 'running') active = true;
    }
    for (const [id, n] of nodes) {
      if (!seen.has(id)) {
        n.root.remove();
        nodes.delete(id);
      }
    }
    $('jobs-empty').hidden = jobs.length > 0;
    return active;
  }

  async function refreshJobs() {
    if (inflight) {
      again = true;
      return;
    }
    inflight = true;
    clearTimeout(pollTimer);
    try {
      const data = await api('/api/jobs');
      anyActive = renderJobs(data.jobs || []);
      let server = t('Server: {running} downloading, {queued} waiting (up to {slots} at a time)',
        { running: data.running, queued: data.queued, slots: data.slots });
      if (data.ram_max > 0) {
        server += ' · ' + t('RAM cache {used} of {max}', { used: fmtBytes(data.ram_used) || zeroBytes(), max: fmtBytes(data.ram_max) });
      }
      $('server').textContent = server;
      $('offline').hidden = true;
    } catch (e) {
      const off = $('offline');
      off.textContent = e.status === 403 ? e.message : t('Reconnecting…');
      off.hidden = false;
    } finally {
      inflight = false;
      if (again) {
        again = false;
        refreshJobs();
      } else {
        pollTimer = setTimeout(refreshJobs, document.hidden ? 20000 : anyActive ? 1500 : 8000);
      }
    }
  }

  // ---------- wiring ----------

  urlIn.addEventListener('input', () => scheduleProbe(700));
  urlIn.addEventListener('paste', () => scheduleProbe(50));
  urlIn.addEventListener('change', () => scheduleProbe(0));

  const pasteBtn = $('paste');
  if (navigator.clipboard && navigator.clipboard.readText) {
    pasteBtn.addEventListener('click', async () => {
      try {
        const text = (await navigator.clipboard.readText()).trim();
        if (text) {
          urlIn.value = text;
          scheduleProbe(0);
        }
      } catch (e) {
        setStatus(t('The browser blocked the clipboard. Long-press the box and choose Paste.'), 'error');
      }
    });
  } else {
    pasteBtn.hidden = true;
  }

  form.querySelectorAll('input[name=mode]').forEach((r) => r.addEventListener('change', () => {
    syncMode();
    savePrefs();
  }));
  $('quality').addEventListener('change', () => {
    prefQuality = $('quality').value;
    updateEstimate();
    savePrefs();
  });
  for (const id of ['container', 'afmt', 'aq']) {
    $(id).addEventListener('change', () => {
      syncMode();
      savePrefs();
    });
  }
  for (const id of ['lang', 'xvideo', 'xaudio']) $(id).addEventListener('change', syncMode);
  $('item').addEventListener('change', () => {
    itemIdx = Number($('item').value) || 0;
    showThumb(media().thumbnail || probe.thumbnail);
    renderMedia();
  });
  for (const id of ['t-start', 't-end']) $(id).addEventListener('input', updateEstimate);
  for (const id of ['o-meta', 'o-thumb', 'o-sb']) $(id).addEventListener('change', savePrefs);
  $('thumb').addEventListener('error', () => { $('thumb').hidden = true; });
  $('reset').addEventListener('click', () => {
    $('lang').value = '';
    $('auto-sub').value = '';
    $('xvideo').value = '';
    $('xaudio').value = '';
    $('t-start').value = '';
    $('t-end').value = '';
    document.querySelectorAll('.sub-cb').forEach((c) => { c.checked = false; });
    syncMode();
  });
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) refreshJobs();
  });
  // The language choice lives in a cookie, so that the server sends the page
  // and its messages in that language.
  for (const b of document.querySelectorAll('.ui-lang')) {
    b.addEventListener('click', () => {
      if (b.dataset.lang === LANG) return;
      document.cookie = `${LANG_COOKIE}=${b.dataset.lang}; Path=/; Max-Age=31536000; SameSite=Lax` +
        (location.protocol === 'https:' ? '; Secure' : '');
      location.reload();
    });
  }

  applyPrefs();
  renderProbe();
  refreshJobs();
  if (urlIn.value) scheduleProbe(0); // the browser restored the field after a reload
})();
