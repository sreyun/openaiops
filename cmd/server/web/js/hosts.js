/* Category/folder badge: CSS ellipsis + full path in title (names are often long). */
function hostCategoryBadgeHTML(h) {
  const raw = String((h && (h.folder_path || h.category)) || "").trim();
  // 徽章只显示末级分组名（最有区分度的部分），完整路径放在悬停提示里；原先显示全路径，
  // 被截成「生产环境 / …」恰好把末级名截掉。
  const leaf = raw ? raw.split("/").map(x => x.trim()).filter(Boolean).pop() || raw : "";
  const label = raw ? esc(leaf) : I18N.t("section.uncategorized");
  const tip = raw
    ? (raw + " · " + I18N.t("section.click_set_folder"))
    : I18N.t("section.click_set_folder");
  return `<span class="cat-badge" data-act="cat" title="${esc(tip)}">${label}</span>`;
}

/** User-facing host label: hostname (ip). Never show raw host id. */
function hostDisplayTitle(h) {
  if (typeof HostPicker !== "undefined" && HostPicker.hostTitle) return HostPicker.hostTitle(h || {});
  const name = (h && h.hostname) ? String(h.hostname).trim() : "";
  const ip = (h && (h.ip || h.agent_ip || h.primary_ip)) ? String(h.ip || h.agent_ip || h.primary_ip).trim() : "";
  if (name && ip) return `${name} (${ip})`;
  if (name) return name;
  if (ip) return ip;
  return I18N.t("ui.unknown_host", "未知主机");
}

/* ---------- 渲染：主机卡片 ---------- */

/* ---------- 批量选择：一次把一批主机挪到同一个分组 ----------
 *
 * 逐台点「变更分组」是十几次弹窗、十几次刷新。选择态刻意做成"开关"而不是常驻复选框：
 * 主机页最高频的动作是点开看详情，常驻复选框会把这个动作挤到一边，也容易误勾。
 */
let HOST_SELECT_MODE = false;
const HOST_SELECTED = new Set();

function hostSelectBoxHTML(h) {
  if (!HOST_SELECT_MODE) return "";
  const on = HOST_SELECTED.has(h.id);
  // 用 span 而不是 label：label 会把点击**转发**给内部的 input，于是同一次点击会走两遍
  // 切换逻辑（选中又取消），表现成"点了没反应"。
  return `<span class="host-pick" title="${esc(I18N.t("section.batch_pick"))}">
    <input type="checkbox" data-host-pick="${esc(h.id)}"${on ? " checked" : ""} aria-label="${esc(I18N.t("section.batch_pick"))}">
  </span>`;
}

/** 选择态下接管卡片/行的点击：勾选而不是打开详情。返回 true 表示已处理。 */
function hostSelectClick(hostEl, ev) {
  if (!HOST_SELECT_MODE || !hostEl) return false;
  if (ev && ev.target && ev.target.closest("[data-act]")) return false;
  const id = hostEl.dataset.id;
  if (!id) return false;
  toggleHostSelected(id);
  return true;
}

function toggleHostSelected(id) {
  if (HOST_SELECTED.has(id)) HOST_SELECTED.delete(id);
  else HOST_SELECTED.add(id);
  // 高亮/勾选框只是外观，批量条才是"下一步能不能点"。外观这一段无论怎么翻车，
  // 都不能挡住批量条重画——否则就是"复选框勾上了，按钮永远是灰的"这种查不出来的失灵。
  try {
    const box = document.querySelector(`[data-host-pick="${cssEsc(id)}"]`);
    if (box) box.checked = HOST_SELECTED.has(id);
    const el = document.querySelector(`.host[data-id="${cssEsc(id)}"]`);
    if (el) el.classList.toggle("picked", HOST_SELECTED.has(id));
  } catch (e) {
    console.error("[aiops] toggleHostSelected paint failed", e);
  }
  renderHostBatchBar();
}

function setHostSelectMode(on) {
  HOST_SELECT_MODE = !!on;
  if (!HOST_SELECT_MODE) HOST_SELECTED.clear();
  invalidateHostRenderCache();
  renderHosts(LAST_HOSTS || []);
  renderHostBatchBar();
}

/** 当前页里可见的主机 id（"全选本页"只作用于看得见的这一页，不偷偷选中翻页外的机器）。 */
function visibleHostIds() {
  return Array.from(document.querySelectorAll("#groups .host[data-id]")).map(el => el.dataset.id);
}

function renderHostBatchBar() {
  const bar = $("hostBatchBar");
  if (!bar) return;
  const toggle = $("hostBatchToggle");
  if (toggle) toggle.classList.toggle("active", HOST_SELECT_MODE);
  if (!HOST_SELECT_MODE) { bar.hidden = true; bar.innerHTML = ""; return; }
  bar.hidden = false;
  const n = HOST_SELECTED.size;
  // 「选中当前分组全部」：树上选中了某个分组（含未分组）时才出现。整组改分组的入口
  // 只藏在右键菜单里等于没有——大多数人不会去右键一棵树。
  const curCount = (typeof CUR_FOLDER === "string") ? hostIdsInFolderSubtree(CUR_FOLDER).length : 0;
  const curBtn = (typeof CUR_FOLDER === "string" && CUR_FOLDER !== "" && curCount)
    ? `<button type="button" class="btn" data-batch="folder-all">${esc(I18N.t("section.batch_select_folder", "选中本组全部").replace("{n}", String(curCount)))} (${curCount})</button>`
    : "";
  bar.innerHTML = `
    <span class="hbb-count">${esc(I18N.t("section.batch_selected"))} <b>${n}</b></span>
    <button type="button" class="btn" data-batch="all">${esc(I18N.t("section.batch_select_page"))}</button>
    ${curBtn}
    <button type="button" class="btn" data-batch="none"${n ? "" : " disabled"}>${esc(I18N.t("section.batch_clear"))}</button>
    <button type="button" class="btn primary" data-batch="folder"${n ? "" : " disabled"}>${esc(I18N.t("section.batch_move"))}</button>
    <button type="button" class="btn ghost" data-batch="exit">${esc(I18N.t("ui.cancel", "取消"))}</button>`;
}

/* 404/405 的专用文案。
 *
 * 这两个码说明请求压根没到业务逻辑：要么面板二进制里没有这条路由（版本过旧），要么前面
 * 有反向代理/WAF 按方法把 POST 拦了。裸状态码对用户毫无指向性——他会以为是权限或参数。 */
function endpointUnavailableMsg(code, resp) {
  // Allow 头是决定性线索，直接摆出来，省掉一轮"请打开 F12 看看"：
  //   Allow: GET, HEAD  → 这条路径在当前二进制里压根没注册，只有 `GET /` 那条兜底匹配上了
  //                       ——面板版本过旧（docker compose up -d 不会自动换镜像）。
  //   Allow: POST       → 路由在，是方法被中间环节改写了。
  //   没有 Allow        → 这个 405 不是服务端 mux 发的，来自前面的代理/WAF。
  var allow = "";
  try { allow = (resp && resp.headers && resp.headers.get("Allow")) || ""; } catch (e) { /* 跨域下读不到头 */ }
  var base = I18N.t("toast.endpoint_unavailable",
    "服务端没有这个接口（HTTP {code}）。多半是面板版本过旧，或前面的反向代理/WAF 拦掉了 POST。请升级面板后重试。")
    .replace("{code}", String(code));
  return allow ? base + " [Allow: " + allow + "]" : base;
}

/* 批量改分组。
 *
 * 两种用法都要一步到位：
 *   - 从没分过组的机器：勾一批 → 选一个分组（或现场新建一个）；
 *   - 已经分好组的机器：勾一批（树上"选中本组全部主机"一次勾完）→ 改到另一个分组。
 *
 * 报错这块吃过亏：以前请求成功之后还要跑一段刷新，刷新里但凡抛一次，
 * catch 就补一个"更新失败"的 toast 盖在"已更新"上面——改其实成了，用户看到的是失败。
 * 现在请求与刷新分成两段：请求失败说清楚是哪一步、服务端说了什么；刷新失败只提示
 * "已更新，请手动刷新"，不再冒充失败。
 */
async function hostBatchMoveFolder() {
  const ids = Array.from(HOST_SELECTED);
  // 一台都没勾就直接 return 等于"点了没反应"——说一句，别让人对着按钮猜。
  if (!ids.length) {
    toast(I18N.t("section.batch_need_pick", "请先勾选要变更分组的主机"), "warn");
    return;
  }
  const folderId = await promptBatchFolderTarget(ids.length);
  if (folderId === null) return;

  // The server takes at most 500 hosts per request (maxBatchFolderHosts):
  // send whole-subtree selections in chunks and add the results up.
  const CHUNK = 500;
  if (ids.length > CHUNK) {
    let count = 0, skipped = [];
    for (let i = 0; i < ids.length; i += CHUNK) {
      const part = ids.slice(i, i + CHUNK);
      try {
        const r = await fetch(`${API}/hosts/folder/batch`, {
          method: "POST", headers: { "Content-Type": "application/json" }, credentials: "same-origin",
          body: JSON.stringify({ host_ids: part, folder_id: folderId })
        });
        const body = await r.json().catch(() => ({}));
        if (!r.ok) {
          toast(I18N.t("toast.update_failed2") + "：" + (body.error || `HTTP ${r.status}`) + ` (${count}/${ids.length})`, "err");
          refresh();
          return;
        }
        count += typeof body.count === "number" ? body.count : part.length;
        if (Array.isArray(body.skipped)) skipped = skipped.concat(body.skipped);
      } catch (e) {
        toast(I18N.t("toast.update_failed") + e + ` (${count}/${ids.length})`, "err");
        refresh();
        return;
      }
    }
    toast(I18N.t("toast.updated", "已更新") + ` ${count}` + (skipped.length ? ` · ${skipped.length} skipped` : ""), "ok");
    HOST_SELECTED.clear();
    refresh();
    return;
  }
  let data = null;
  try {
    const r = await fetch(`${API}/hosts/folder/batch`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ host_ids: ids, folder_id: folderId })
    });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) {
      // 带上状态码：401/403/404 与业务校验失败是完全不同的排查方向，
      // 只说一句"更新失败"等于把人留在原地。
      //
      // 404/405 要单独说：这两个码意味着**请求根本没走到业务逻辑**——路由不存在（面板版本
      // 过旧）或被前置反代/WAF 按方法拦掉了。给用户一句裸的 "HTTP 405" 等于让他去猜是
      // 权限、是参数还是版本；这三条的排查方向完全不同。
      console.error("[aiops] batch folder failed", r.status, body, { url: `${API}/hosts/folder/batch`, ids, folderId });
      if (r.status === 404 || r.status === 405) {
        // 这条路由不在（老二进制、或前置 WAF 单独拦了这个路径）时退回逐台改：
        // 单台接口老得多，现场"一个个改能成、批量就是不行"正是这种组合。
        // 批量在这里只是优化，不该决定功能可用与否。
        data = await hostBatchMoveFolderOneByOne(ids, folderId, r);
        if (!data) return;
      } else {
        const why = body.error || `HTTP ${r.status}`;
        toast(I18N.t("toast.update_failed2") + "：" + why, "err");
        return;
      }
    } else {
      data = body;
    }
  } catch (e) {
    console.error("[aiops] batch folder request error", e);
    toast(I18N.t("toast.update_failed") + e, "err");
    return;
  }

  const changed = typeof data.count === "number" ? data.count : ids.length;
  const skipped = Array.isArray(data.skipped) ? data.skipped.length : 0;
  toast(skipped
    ? I18N.t("section.batch_moved_partial", "已变更 {n} 台，跳过 {m} 台（已删除或无权限）")
        .replace("{n}", String(changed)).replace("{m}", String(skipped))
    : I18N.t("toast.category_updated"), skipped ? "info" : "ok");

  try {
    setHostSelectMode(false);
    await loadHostFolders();
    await afterHostFolderChange();
  } catch (e) {
    // 已经改成了，只是界面没跟上——别再报一次"失败"。
    console.error("[aiops] batch folder refresh failed", e);
    toast(I18N.t("toast.saved_need_refresh", "已更新，界面刷新失败，请手动刷新页面"), "info");
  }
}

/* 批量接口不在时的兜底：逐台调用单台接口。
 *
 * 并发压到 4：几百台机器一次性打出去既没必要，也容易被前面的限流/WAF 判成异常流量。
 * 返回值刻意与批量接口同形（count/skipped），调用方后面的逻辑一行都不用改。
 * 全都失败就返回 null，由调用方按"接口不存在"照常报错——那才是真实原因。
 */
async function hostBatchMoveFolderOneByOne(ids, folderId, resp) {
  const skipped = [];
  let done = 0;
  const queue = ids.slice();
  let aborted = false;
  const worker = async () => {
    for (;;) {
      const id = queue.shift();
      if (id === undefined) return;
      // 前几台就全军覆没说明不是"批量路由缺失"而是整条链路不通——别把剩下几百台
      // 也挨个撞一遍。
      if (aborted || (!done && skipped.length >= 3)) { aborted = true; return; }
      try {
        const r = await fetch(`${API}/hosts/${encodeURIComponent(id)}/folder`, {
          method: "POST", headers: { "Content-Type": "application/json" },
          credentials: "same-origin",
          body: JSON.stringify({ folder_id: folderId })
        });
        if (r.ok) done++; else skipped.push(id);
      } catch (e) {
        skipped.push(id);
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(4, ids.length) }, worker));
  if (!done) {
    toast(endpointUnavailableMsg(resp.status, resp), "err");
    return null;
  }
  // 成了，但面板确实老——顺带提醒一句，否则这条兜底会把"该升级了"永远藏起来。
  console.warn("[aiops] batch folder endpoint missing, fell back to per-host calls", { done, skipped: skipped.length });
  toast(I18N.t("section.batch_fallback_used", "批量接口不可用，已逐台变更（建议升级面板）"), "info");
  return { count: done, skipped: skipped };
}

/* 批量目标分组选择：在现有分组之外多给一个"新建分组…"。
 *
 * 用户要的"把这批机器换个分组名"，如果只能先去树上建一个、再回来勾一遍，
 * 中间还要记住自己刚才选了哪些机器——选择态一散就得重来。 */
async function promptBatchFolderTarget(count) {
  const flat = flattenHostFolders(HOST_FOLDERS.folders || []);
  const options = [{ id: "__ungrouped__", path: I18N.t("section.uncategorized") }]
    .concat(flat.map(f => ({ id: f.id, path: f.path })))
    .concat([{ id: "__new__", path: I18N.t("section.batch_new_folder", "＋ 新建分组…") }]);
  const picked = await promptMoveFolder({
    hostname: I18N.t("section.batch_hosts_n").replace("{n}", String(count)),
    options,
    currentId: ""
  });
  if (picked !== "__new__") return picked;

  const res = await promptFolderName({
    title: I18N.t("section.folder_add_root"),
    parentPath: "",
    defaultValue: "",
    placeholder: I18N.t("section.folder_name_ph")
  });
  const name = res && String(res.name || "").trim();
  if (!name) return null;
  try {
    const r = await fetch(`${API}/host-folders`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ parent_id: "", name })
    });
    const body = await r.json().catch(() => ({}));
    const newId = body && body.folder && body.folder.id;
    if (!r.ok || !newId) {
      if (r.status === 404 || r.status === 405) { toast(endpointUnavailableMsg(r.status, r), "err"); return null; }
      toast(body.error || (I18N.t("toast.update_failed2") + `：HTTP ${r.status}`), "err");
      return null;
    }
    await loadHostFolders();
    renderHostTree();
    return newId;
  } catch (e) {
    toast(I18N.t("toast.update_failed") + e, "err");
    return null;
  }
}

function bindHostBatchOnce() {
  if (window._htxBatchBound) return;
  window._htxBatchBound = true;
  document.addEventListener("click", async (e) => {
    if (e.target.closest("#hostBatchToggle")) { setHostSelectMode(!HOST_SELECT_MODE); return; }
    const pick = e.target.closest("[data-host-pick]");
    if (pick) {
      e.stopPropagation();
      const id = pick.getAttribute("data-host-pick");
      if (HOST_SELECTED.has(id) !== pick.checked) toggleHostSelected(id);
      else { // 勾选框自身状态已由浏览器切换，同步集合
        if (pick.checked) HOST_SELECTED.add(id); else HOST_SELECTED.delete(id);
        const el = document.querySelector(`.host[data-id="${cssEsc(id)}"]`);
        if (el) el.classList.toggle("picked", pick.checked);
        renderHostBatchBar();
      }
      return;
    }
    const act = e.target.closest("[data-batch]");
    if (!act) return;
    switch (act.getAttribute("data-batch")) {
      case "all":
        visibleHostIds().forEach(id => HOST_SELECTED.add(id));
        invalidateHostRenderCache();
        renderHosts(LAST_HOSTS || []);
        renderHostBatchBar();
        break;
      case "none":
        HOST_SELECTED.clear();
        invalidateHostRenderCache();
        renderHosts(LAST_HOSTS || []);
        renderHostBatchBar();
        break;
      case "folder-all": pickHostsInFolder(CUR_FOLDER); break;
      case "folder": await hostBatchMoveFolder(); break;
      case "exit": setHostSelectMode(false); break;
    }
  });
}

function hostCard(h) {
  const m = h.latest || {};
  const swap = (m.swap_total || 0) > 0
    ? bar(I18N.t("section.swap"), m.swap_percent || 0, (m.swap_percent || 0).toFixed(1) + "% · " + fmtGB(m.swap_used || 0) + "/" + fmtGB(m.swap_total || 0) + I18N.t("unit.gb"))
    : "";
  const disks = (Array.isArray(m.disks) ? m.disks : []).filter(d => !isNoiseMount(d.path));
  const disksHtml = disks.length
    ? disks.map(d => {
        const shortPath = shortenMountPath(d.path);
        const label = I18N.t("ui.disk_label") + " " + esc(shortPath) + (d.percent >= 90 ? " " : "");
        return bar(label, d.percent, d.percent.toFixed(1) + "% · " + fmtGB(d.used) + "/" + fmtGB(d.total) + I18N.t("unit.gb"), undefined, d.path);
      }).join("")
    : bar(I18N.t("ui.disk"), m.disk_percent || 0, (m.disk_percent || 0).toFixed(1) + "% · " + fmtGB(m.disk_used || 0) + "/" + fmtGB(m.disk_total || 0) + I18N.t("unit.gb"), "disk");
  const gpus = Array.isArray(m.gpus) ? m.gpus : [];
  const gpusHtml = gpus.map(g => {
    const util = Math.max(0, Math.min(g.util_percent || 0, 100));
    const memTxt = (g.mem_total || 0) > 0 ? " · " + I18N.t("ui.gpu_mem_short") + " " + fmtGB(g.mem_used || 0) + "/" + fmtGB(g.mem_total || 0) + I18N.t("unit.gb") : "";
    const tempTxt = (g.temp || 0) > 0 ? " · " + Math.round(g.temp) + "℃" : "";
    const powerTxt = (+g.power_w || 0) > 0 ? " · " + Math.round(+g.power_w) + "W" : "";
    // 带序号："GPU3 A100"——8 块同型号卡在卡片上不再是 8 行一模一样的标签。
    const idx = (g.index != null && g.index !== "") ? esc(String(g.index)) : "";
    const name = esc((g.name || "GPU").slice(0, 22));
    // 只对温度/硬件降频亮警示：满载时撞功耗墙（sw_power_cap）是常态，亮了只会是噪音。
    const badThr = (g.throttle_reasons || []).filter(r => r !== "sw_power_cap");
    const thr = badThr.length ? ` <span class="warn" title="${esc(badThr.join(", "))}"><svg class=ico aria-hidden=true><use href=#i-alert></use></svg></span>` : "";
    return `<div class="metric gpu"><div class="row"><span class="label">GPU${idx} ${name}${thr}</span>
      <span class="val mono">${(g.util_percent || 0).toFixed(0)}%${memTxt}${tempTxt}${powerTxt}</span></div>
      <div class="bar"><div class="fill" style="width:${util}%;background:${usageColor(g.util_percent || 0)}"></div></div></div>`;
  }).join("");
  let chips = "";
  if (h.custom && Object.keys(h.custom).length) {
    chips = `<div class="chips">` + Object.entries(h.custom).sort().map(([k, v]) => {
      const isDown = /\.up$/.test(k) && v === 0;
      const num = Number.isInteger(v) ? v : v.toFixed(1);
      return `<span class="chip ${isDown ? "crit" : ""}">${esc(k)} <b>${num}</b></span>`;
    }).join("") + `<span class="chip-label">${I18N.t("section.custom_metrics")}</span></div>`;
  }
  const loadTitle = I18N.t("section.load_avg") + (h.os === "windows" ? I18N.t("misc.windows_approx") : "");
  const lastCell = !h.online
    ? `<span class="g offline-tag" title="${I18N.t("section.last_seen")} ${fmtDateTime(h.last_seen)}"><svg class=ico aria-hidden=true><use href=#i-alert></use></svg> ${I18N.t("ui.offline_status")} ${ago(h.last_seen)}</span>`
    : h.stale
      ? `<span class="g stale-tag" title="${I18N.t("section.data_stale")}，${I18N.t("section.last_seen")} ${fmtDateTime(h.last_seen)}"><svg class=ico aria-hidden=true><use href=#i-alert></use></svg> ${I18N.t("ui.data")} ${ago(h.last_seen)}</span>`
      : `<span class="g">${I18N.t("ui.running")} ${fmtUptime(m.uptime || 0)}</span>`;
  const agentVer = (typeof agentVersionBadgeHTML === "function") ? agentVersionBadgeHTML(h) : "";
  // 内核版本跟在 Agent 版本后面，同一行。内核串可以很长（"6.12.100+deb13-amd64"），
  // 所以这里只给它剩余空间并允许省略号——放不下不换行、不把卡片撑宽，鼠标悬停看全文。
  const kernBadge = h.kernel
    ? `<span class="kern-badge mono" title="${esc(I18N.t("section.kernel") + ": " + h.kernel)}">${esc(h.kernel)}</span>`
    : "";
  const agentSel = (typeof agentSelectCheckboxHTML === "function") ? agentSelectCheckboxHTML(h) : "";
  const outdatedCls = (typeof agentHostCardClass === "function") ? agentHostCardClass(h) : "";
  // 卡片头只留「主机名 + 分组 + 终端/桌面/删除」。系统类型与 Agent 版本挪到 IP 那行下面
  // 单独一行：这两个徽标是定宽内容（"WINDOWS" + "Agent v0.19.68" 就 ~150px），与分组徽标、
  // 三个按钮挤在同一行时，标题分到的宽度会被压到 0——主机名整个消失，头一行只剩一排标签。
  // 名字是卡片上最该先看到的东西，不该和标签抢位置。
  return `<div class="host ${h.online ? "online" : "offline"}${outdatedCls}${HOST_SELECTED.has(h.id) ? " picked" : ""}" tabindex="0" data-id="${esc(h.id)}" data-name="${esc(hostDisplayTitle(h))}" data-cat="${esc(h.category || "")}" data-folder="${esc(h.folder_id || "")}">
    <div class="host-head">
      <div class="host-name">${hostSelectBoxHTML(h)}${agentSel}<span class="dot ${h.online ? "on" : "off"}"></span>
        <div class="hn" data-act="detail" title="${esc(hostDisplayTitle(h))}">${esc(hostDisplayTitle(h))}</div>
      </div>
      <div class="host-tags">
        ${hostCategoryBadgeHTML(h)}
        ${(h.online && TERMINAL_ENABLED) ? `<button class="term-btn" data-act="term" title="${I18N.t('section.terminal_desc')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg></button>` : ""}
        ${(h.online && DESKTOP_ENABLED) ? `<button class="term-btn desktop-btn" data-act="desktop" title="${I18N.t('desktop.btn_title')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg></button>` : ""}
        <button class="x-btn" data-act="del" title="${I18N.t("ui.delete")}">✕</button>
      </div>
    </div>
    <div class="host-meta" title="${esc([h.ip, h.platform, h.arch].filter(Boolean).join(" · "))}">
      <span class="hm-ip mono">${h.ip ? esc(h.ip) : "—"}</span>
      <span class="hm-sep">·</span>
      <span class="hm-os">${esc(h.platform || "—")}${h.arch ? " · " + esc(h.arch) : ""}</span>
    </div>
    <div class="host-sys">
      <span class="os-badge">${esc((h.os || "?").toUpperCase())}</span>
      ${agentVer}
      ${kernBadge}
    </div>
    ${bar("CPU", m.cpu_percent || 0, (m.cpu_percent || 0).toFixed(1) + "% · " + (m.cpu_cores || 0) + I18N.t("ui.cores"), "cpu")}
    ${bar(I18N.t("ui.memory"), m.mem_percent || 0, (m.mem_percent || 0).toFixed(1) + "% · " + fmtGB(m.mem_used || 0) + "/" + fmtGB(m.mem_total || 0) + I18N.t("unit.gb"), "mem")}
    ${swap}
    ${disksHtml}
    ${gpusHtml}
    <div class="loadline" title="${loadTitle}">
      <div class="load-cell"><div class="lv mono">${(m.load1 || 0).toFixed(2)}</div><div class="lk">${I18N.t("section.load_1m")}</div></div>
      <div class="load-cell"><div class="lv mono">${(m.load5 || 0).toFixed(2)}</div><div class="lk">${I18N.t("section.load_5m")}</div></div>
      <div class="load-cell"><div class="lv mono">${(m.load15 || 0).toFixed(2)}</div><div class="lk">${I18N.t("section.load_15m")}</div></div>
    </div>
    ${chips}
    <div class="foot">
      <span class="g">↑<span class="mono">${fmtRate(m.net_sent_rate || 0)}</span> ↓<span class="mono">${fmtRate(m.net_recv_rate || 0)}</span></span>
      <span class="g"><svg class=ico aria-hidden=true><use href=#i-database></use></svg><span class="mono">${I18N.t("ui.disk_read")} ${fmtIORate(m.disk_read_rate || 0)}</span> <span class="mono">${I18N.t("ui.disk_write")} ${fmtIORate(m.disk_write_rate || 0)}</span></span>
      <span class="g"><svg class=ico aria-hidden=true><use href=#i-database></use></svg><span class="mono">${fmtIOPS((m.disk_read_iops || 0) + (m.disk_write_iops || 0))} ${I18N.t("unit.iops")}</span></span>
      <span class="g"><svg class=ico aria-hidden=true><use href=#i-link></use></svg><span class="mono">${m.net_conns || 0}</span> ${I18N.t("section.connections")}</span>
      <span class="g"><svg class=ico aria-hidden=true><use href=#i-chart></use></svg><span class="mono">${m.proc_count || 0}</span> ${I18N.t("section.processes")}</span>
      ${lastCell}
    </div>
  </div>`;
}

/* ---------- 渲染：主机列表表头（列表视图） ---------- */
// Column labels turn the dense row into a scannable table. The header reuses the
// row's column classes so both react to the same container queries and stay
// aligned when a column drops out on narrow layouts.
function hostListHeader() {
  const sel = (typeof agentSelectSpacerHTML === "function") ? agentSelectSpacerHTML() : "";
  return `<div class="hrow-head" role="row">
    ${sel}<span class="hrow-dot" aria-hidden="true"></span>
    <div class="hrow-id">${esc(I18N.t("ui.col_host", "主机"))}</div>
    <span class="hh-os">${esc(I18N.t("ui.col_os", "系统"))}</span>
    <span class="hh-cat">${esc(I18N.t("ui.col_group", "分组"))}</span>
    <div class="hrow-metrics">${esc(I18N.t("ui.col_usage", "资源使用"))}</div>
    <span class="hrow-net">${esc(I18N.t("ui.col_net", "网络"))}</span>
    <span class="hrow-load">${esc(I18N.t("ui.col_load", "负载"))}</span>
    <span class="hrow-last">${esc(I18N.t("ui.col_status", "状态"))}</span>
    <span class="hrow-actions">${esc(I18N.t("ui.col_actions", "操作"))}</span>
  </div>`;
}

/* ---------- 渲染：主机列表行（列表视图） ---------- */
function hostRow(h) {
  const m = h.latest || {};
  const disks = (Array.isArray(m.disks) ? m.disks : []).filter(d => !isNoiseMount(d.path));
  const diskMax = disks.length ? Math.max(...disks.map(d => d.percent)) : (m.disk_percent || 0);
  const gpus = Array.isArray(m.gpus) ? m.gpus : [];
  const gpuMax = gpus.length ? Math.max(...gpus.map(g => g.util_percent || 0)) : null;
  // Mini metric bar: label + progress bar + value
  const miniBar = (label, v) => {
    const pct = Math.max(0, Math.min(v || 0, 100));
    const color = usageColor(v || 0);
    return `<div class="hrow-mbar" title="${label} ${pct.toFixed(1)}%">
      <span class="hm-k">${label}</span>
      <div class="hm-track"><div class="hm-fill" style="width:${pct}%;background:${color}"></div></div>
      <span class="hm-v mono" style="color:${color}">${pct.toFixed(0)}%</span>
    </div>`;
  };
  const isStale = h.online && h.stale;
  const statusCls = !h.online ? "offline" : isStale ? "stale" : "online";
  const last = !h.online
    ? `<span class="hrow-status offline" title="${I18N.t("section.last_seen")} ${fmtDateTime(h.last_seen)}"><svg class=ico aria-hidden=true><use href=#i-alert></use></svg> ${I18N.t("ui.offline_status")} ${ago(h.last_seen)}</span>`
    : isStale
      ? `<span class="hrow-status stale" title="${I18N.t('section.data_stale')}"><svg class=ico aria-hidden=true><use href=#i-alert></use></svg> ${ago(h.last_seen)}</span>`
      : `<span class="hrow-status online">${I18N.t("ui.running")} ${fmtUptime(m.uptime || 0)}</span>`;
  const termBtn = (h.online && TERMINAL_ENABLED)
    ? `<button class="term-btn" data-act="term" title="${I18N.t('ui.remote_terminal')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg></button>`
    : "";
  const deskBtn = (h.online && DESKTOP_ENABLED)
    ? `<button class="term-btn desktop-btn" data-act="desktop" title="${I18N.t('desktop.btn_title')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg></button>`
    : "";
  // Rendered even when the platform reports no load average: an omitted cell
  // would pull every following column left and break alignment with the header.
  const loadStr = m.load1 !== undefined ? `${I18N.t("ui.load")} ${(m.load1||0).toFixed(2)} / ${(m.load5||0).toFixed(2)}` : "—";
  const ipTitle = h.ip ? esc(h.ip) : "";
  const agentVer = (typeof agentVersionBadgeHTML === "function") ? agentVersionBadgeHTML(h) : "";
  const agentSel = (typeof agentSelectCheckboxHTML === "function") ? agentSelectCheckboxHTML(h) : "";
  const outdatedCls = (typeof agentHostCardClass === "function") ? agentHostCardClass(h) : "";
  return `<div class="host hrow ${statusCls}${outdatedCls}${HOST_SELECTED.has(h.id) ? " picked" : ""}" tabindex="0" data-id="${esc(h.id)}" data-name="${esc(hostDisplayTitle(h))}" data-cat="${esc(h.category || "")}" data-folder="${esc(h.folder_id || "")}">
    ${hostSelectBoxHTML(h)}${agentSel}<span class="hrow-dot ${h.online ? "on" : "off"}"></span>
    <div class="hrow-id">
      <div class="hrow-name" data-act="detail" title="${esc(hostDisplayTitle(h))}">${esc(hostDisplayTitle(h))}</div>
      <div class="hrow-sub" title="${ipTitle}">${h.ip ? `<span class="mono">${esc(h.ip)}</span>` : ""}${h.platform ? `<span class="hrow-sep">·</span>${esc(h.platform)}` : ""}${agentVer ? `<span class="hrow-sep">·</span>${agentVer}` : ""}</div>
    </div>
    <span class="os-badge">${esc((h.os || "?").toUpperCase())}</span>
    ${hostCategoryBadgeHTML(h)}
    <div class="hrow-metrics">
      ${miniBar("CPU", m.cpu_percent)}${miniBar(I18N.t("ui.memory"), m.mem_percent)}${miniBar(I18N.t("ui.disk"), diskMax)}${gpuMax !== null ? miniBar("GPU", gpuMax) : ""}
    </div>
    <span class="hrow-net g">↑<span class="mono">${fmtRate(m.net_sent_rate || 0)}</span> ↓<span class="mono">${fmtRate(m.net_recv_rate || 0)}</span></span>
    <span class="hrow-load mono">${loadStr}</span>
    <span class="hrow-last">${last}</span>
    <span class="ch-actions hrow-actions">${termBtn}${deskBtn}<button class="mini-btn del" data-act="del" title="${I18N.t("ui.delete")}">✕</button></span>
  </div>`;
}

function setCurFolder(id) {
  CUR_FOLDER = id || "";
  try { localStorage.setItem("aiops_host_folder", CUR_FOLDER); } catch (e) {}
  HOST_PAGE = 1;
}

function setCurType(key) {
  CUR_TYPE = key || "";
  try { localStorage.setItem("aiops_host_type", CUR_TYPE); } catch (e) {}
  HOST_PAGE = 1;
}

function setHostTreeMode(mode) {
  HOST_TREE_MODE = mode === "type" ? "type" : "folder";
  try { localStorage.setItem("aiops_host_tree_mode", HOST_TREE_MODE); } catch (e) {}
  HOST_PAGE = 1;
}

function persistHostTreeCollapsed() {
  try { localStorage.setItem("aiops_host_tree_collapsed", JSON.stringify([...HOST_TREE_COLLAPSED])); } catch (e) {}
}

/* ---------- 收藏：与新控制台（Vue）共用同一个 localStorage 键，两边收藏同一份 ---------- */
function loadHostTreeFavs() {
  try {
    const arr = JSON.parse(localStorage.getItem("aiops_host_tree_favs") || "[]");
    return Array.isArray(arr) ? arr.filter(x => typeof x === "string") : [];
  } catch (e) { return []; }
}
let HOST_TREE_FAVS = loadHostTreeFavs();
// 搜索行是否展开：由工具栏放大镜图标触发，有筛选词时强制保持展开。
let HOST_TREE_SEARCH_OPEN = false;

function persistHostTreeFavs() {
  try { localStorage.setItem("aiops_host_tree_favs", JSON.stringify(HOST_TREE_FAVS)); } catch (e) {}
}

function toggleHostFav(id) {
  if (!id) return;
  const i = HOST_TREE_FAVS.indexOf(id);
  if (i >= 0) HOST_TREE_FAVS.splice(i, 1);
  else HOST_TREE_FAVS.push(id);
  persistHostTreeFavs();
  renderHostTree();
}

/** 分组的祖先链（不含自身）：收藏跳转时全部展开，目标才不会被藏起来。 */
function hostFolderAncestorIds(id) {
  const trail = [];
  const walk = (list, acc) => {
    for (const n of list || []) {
      if (n.id === id) { trail.push.apply(trail, acc); return true; }
      if (walk(n.children || [], acc.concat(n.id))) return true;
    }
    return false;
  };
  walk(HOST_FOLDERS.folders || [], []);
  return trail;
}

/** 收藏固定区：钉在树顶，只保留仍然存在的分组；分组被删后自然掉出去。 */
function hostFavsHTML() {
  if (HOST_TREE_MODE !== "folder" || !HOST_TREE_FAVS.length) return "";
  const flat = flattenHostFolders(HOST_FOLDERS.folders || []);
  const rows = HOST_TREE_FAVS.map(id => flat.find(f => f.id === id)).filter(Boolean).map(f => {
    const cnt = (HOST_FOLDERS.counts && HOST_FOLDERS.counts[f.id]) || { total: 0 };
    return `<div class="htx-fav-row${CUR_FOLDER === f.id ? " selected" : ""}" data-fav-sel="${esc(f.id)}" role="button" tabindex="0" title="${esc(f.path)}">
      <span class="htx-fav-name">${esc(f.name)}</span>
      <span class="htx-count">${cnt.total || 0}</span>
      <button type="button" class="htx-act htx-fav-del" data-fav-del="${esc(f.id)}" title="${esc(I18N.t("section.fav_remove", "取消收藏"))}">✕</button>
    </div>`;
  }).join("");
  if (!rows) return "";
  return `<div class="htx-favs" role="group" aria-label="${esc(I18N.t("section.fav_title", "收藏"))}">
    <div class="htx-favs-head"><span class="htx-favs-star" aria-hidden="true">★</span>${esc(I18N.t("section.fav_title", "收藏"))}</div>
    ${rows}
  </div>`;
}

function hostFolderMatchSet(folderId) {
  if (!folderId) return null;
  if (folderId === "__ungrouped__") return new Set(["__ungrouped__"]);
  const ids = new Set();
  const walk = (nodes) => {
    for (const n of nodes || []) {
      if (n.id === folderId) {
        const collect = (x) => { ids.add(x.id); (x.children || []).forEach(collect); };
        collect(n);
        return true;
      }
      if (walk(n.children)) return true;
    }
    return false;
  };
  if (!walk(HOST_FOLDERS.folders || []) || ids.size === 0) {
    // Stale localStorage / deleted folder — clear filter instead of emptying the list.
    if (CUR_FOLDER === folderId) setCurFolder("");
    return null;
  }
  return ids;
}

function flattenHostFolders(folders, prefix) {
  const out = [];
  (folders || []).forEach(n => {
    const path = prefix ? prefix + " / " + n.name : n.name;
    out.push({ id: n.id, name: n.name, path });
    out.push(...flattenHostFolders(n.children || [], path));
  });
  return out;
}

/** 主机的分组归属，归一化"未分组"的两种写法（没有条目 / 显式哨兵）。 */
function hostFolderIdNorm(h) {
  const fid = String((h && h.folder_id) || "").trim();
  return fid && fid !== "__ungrouped__" ? fid : "__ungrouped__";
}

/** 分组自身 + 全部子孙分组的 id。整组搬迁要连子分组一起搬，否则"选中本组"名不副实。
 *  注意：模块拼接成一个脚本，函数声明同名时后一个覆盖前一个——这里原来也叫
 *  folderSubtreeIds，被下面 (folders, id) 版本覆盖后，按分组批量选择与主机列表全部失效。 */
function folderSubtreeIdList(folderId, folders) {
  const list = folders || (HOST_FOLDERS.folders || []);
  for (const n of list) {
    if (n.id === folderId) {
      const out = [n.id];
      const walk = (nodes) => (nodes || []).forEach(c => { out.push(c.id); walk(c.children); });
      walk(n.children);
      return out;
    }
    const hit = folderSubtreeIdList(folderId, n.children || []);
    if (hit.length) return hit;
  }
  return [];
}

/** 某个分组（含子分组）下的全部主机 id——不受当前分页/筛选限制。 */
function hostIdsInFolderSubtree(folderId) {
  const hosts = Array.isArray(LAST_HOSTS) ? LAST_HOSTS : [];
  if (!folderId) return hosts.map(h => h.id);   // 树根「全部主机」
  if (folderId === "__ungrouped__") {
    return hosts.filter(h => hostFolderIdNorm(h) === "__ungrouped__").map(h => h.id);
  }
  const ids = new Set(folderSubtreeIdList(folderId));
  if (!ids.size) return [];
  return hosts.filter(h => ids.has(hostFolderIdNorm(h))).map(h => h.id);
}

/** 选中某个分组下的全部主机，直接进入批量模式（"整组改分组"就是一次点击 + 一次选择）。 */
function pickHostsInFolder(folderId) {
  const ids = hostIdsInFolderSubtree(folderId);
  if (!ids.length) {
    toast(I18N.t("section.batch_pick_empty", "该分组下没有主机"), "info");
    return;
  }
  HOST_SELECT_MODE = true;
  HOST_SELECTED.clear();
  ids.forEach(id => HOST_SELECTED.add(id));
  invalidateHostRenderCache();
  renderHosts(LAST_HOSTS || []);
  renderHostBatchBar();
  toast(I18N.t("section.batch_picked_n", "已选中 {n} 台主机").replace("{n}", String(ids.length)), "ok");
}

function hostTypeKey(h) {
  const p = (h.platform || "").trim();
  if (p) return p;
  const os = (h.os || "").trim().toLowerCase();
  if (os === "windows") return "Windows";
  if (os === "darwin" || os === "macos") return "macOS";
  if (os === "linux") return "Linux";
  return os ? os : I18N.t("section.type_unknown");
}

function hostInFolderFilter(h, matchSet) {
  if (!matchSet) return true;
  const fid = h.folder_id || "__ungrouped__";
  return matchSet.has(fid);
}

function hostInTypeFilter(h) {
  if (!CUR_TYPE) return true;
  return hostTypeKey(h) === CUR_TYPE;
}

function currentHostsCrumb() {
  const q = String(HOST_SEARCH || "").trim();
  if (q) {
    return I18N.t("section.host_search_results", "搜索结果") + " · " + q;
  }
  if (HOST_TREE_MODE === "type") {
    return CUR_TYPE
      ? I18N.t("section.type_tree") + " / " + CUR_TYPE
      : I18N.t("section.all_hosts_tree");
  }
  if (!CUR_FOLDER) return I18N.t("section.all_hosts_tree");
  if (CUR_FOLDER === "__ungrouped__") return I18N.t("section.uncategorized");
  const flat = flattenHostFolders(HOST_FOLDERS.folders || []);
  const cur = flat.find(x => x.id === CUR_FOLDER);
  return cur ? cur.path : CUR_FOLDER;
}

/** Build searchable haystack for a host (id / name / IP / OS / folder…). */
function hostSearchHaystack(h) {
  if (!h) return "";
  const parts = [
    h.id, h.hostname, h.ip, h.os, h.platform, h.arch, h.kernel, h.agent_version,
    h.category, h.folder_path, h.folder_id,
  ];
  return parts.filter(Boolean).join(" ");
}

/**
 * Match host against search query.
 * - Multi-token (space-separated): every token must match.
 * - Scoped to current tree folder/type only when query is empty;
 *   active search always matches across all hosts (see renderHosts).
 */
function hostMatchesSearch(h, query) {
  return matchesSearchTokens(hostSearchHaystack(h), query);
}

function normalizeHostSearchText(s) {
  return normalizeSearchText(s);
}

function invalidateHostRenderCache() {
  LAST_RENDER_KEY = "";
  HOST_DOM_CACHE = {};
}

async function loadHostFolders() {
  try {
    const r = await fetch(`${API}/host-folders`);
    if (!r.ok) return;
    const data = await r.json();
    HOST_FOLDERS = {
      folders: data.folders || [],
      assign: data.assign || {},
      paths: data.paths || {},
      counts: data.counts || {}
    };
  } catch (e) {}
}

/** Auto-refresh host/type trees (and open pickers) after a host joins/leaves. */
let _hostTreeAutoTimer = null;
let _hostTreeAutoBusy = false;
let _hostTreeAutoQueued = null; // latest opts while busy (coalesce, never drop)
window._hostTreeAutoInside = false;
async function refreshHostTreesAuto(opts) {
  const o = opts || {};
  if (_hostTreeAutoTimer) { clearTimeout(_hostTreeAutoTimer); _hostTreeAutoTimer = null; }
  const delay = o.immediate ? 0 : 180;
  return new Promise(resolve => {
    _hostTreeAutoTimer = setTimeout(async () => {
      _hostTreeAutoTimer = null;
      if (_hostTreeAutoBusy) {
        _hostTreeAutoQueued = o;
        resolve();
        return;
      }
      _hostTreeAutoBusy = true;
      window._hostTreeAutoInside = true;
      try {
        if (o.forceHosts !== false && typeof fetchHostsList === "function") {
          await fetchHostsList({ force: true });
        }
        if (typeof loadHostFolders === "function") await loadHostFolders();
        const activeView = document.querySelector(".view.active")?.id.replace("view-", "") || "";
        if (activeView === "hosts" && typeof renderHosts === "function") {
          renderHosts(LAST_HOSTS || []);
        } else if (typeof renderHostTree === "function" && $("hostTree")) {
          renderHostTree();
        }
        try {
          document.dispatchEvent(new CustomEvent("aiops:host-trees-refresh", {
            detail: { hosts: LAST_HOSTS || [] }
          }));
        } catch (_) {}
      } catch (_) {}
      window._hostTreeAutoInside = false;
      _hostTreeAutoBusy = false;
      const queued = _hostTreeAutoQueued;
      _hostTreeAutoQueued = null;
      resolve();
      if (queued) refreshHostTreesAuto(Object.assign({}, queued, { immediate: false }));
    }, delay);
  });
}

/* ---- 树里的主机节点：每个分组下直接列出其主机（状态点 + 主机名 + IP），点击打开详情 ---- */
// 一个分组里主机多于此数时默认折叠（用户展开过则记住），避免大机群把树撑得过长。
const HOST_TREE_AUTO_COLLAPSE = 30;
// 单个分组最多渲染的主机行数；超出部分给出"还有 N 台"，请用搜索或右侧列表查看。
const HOST_TREE_HOST_CAP = 200;
// 用户手动展开过的大分组（会话内记住）。
const HOST_TREE_EXPANDED = new Set();
// 每次渲染树时重建：分组 id / 系统类型 → 主机（按 IP 排序）。
let HOST_TREE_HMAP = { folder: {}, type: {} };

function buildHostTreeMap() {
  const folder = {}, type = {};
  (LAST_HOSTS || []).forEach(h => {
    const fid = h.folder_id || "__ungrouped__";
    (folder[fid] = folder[fid] || []).push(h);
    const tk = hostTypeKey(h);
    (type[tk] = type[tk] || []).push(h);
  });
  Object.values(folder).forEach(list => list.sort(compareHostsByIP));
  Object.values(type).forEach(list => list.sort(compareHostsByIP));
  HOST_TREE_HMAP = { folder, type };
}

function hostMatchesTreeQ(h, q) {
  if (!q) return true;
  return [h.hostname, h.ip, h.id].some(v => String(v || "").toLowerCase().includes(q));
}

function treeHostsFor(kind, id, q) {
  const list = (HOST_TREE_HMAP[kind] && HOST_TREE_HMAP[kind][id]) || [];
  return q ? list.filter(h => hostMatchesTreeQ(h, q)) : list;
}

/** 折叠状态：显式折叠 > 显式展开 > 主机过多时默认折叠。搜索时一律展开。 */
function hostTreeCollapsed(toggleId, directHosts, q) {
  if (q) return false;
  if (HOST_TREE_COLLAPSED.has(toggleId)) return true;
  if (HOST_TREE_EXPANDED.has(toggleId)) return false;
  return directHosts > HOST_TREE_AUTO_COLLAPSE;
}

function hostTreeHostRowsHTML(list) {
  const shown = list.slice(0, HOST_TREE_HOST_CAP);
  const rows = shown.map(h => {
    const name = h.hostname || h.id || "";
    const ip = h.ip || "";
    const state = h.online ? I18N.t("ui.online", "在线") : I18N.t("ui.offline", "离线");
    const tip = [name, ip, state].filter(Boolean).join(" · ");
    return `<div class="htx-node htx-host is-leaf${h.online ? "" : " is-off"}" data-host-open="${esc(h.id)}" data-host-name="${esc(name)}" role="treeitem" tabindex="0" title="${esc(tip)}">
      ${hostTreeCaretHTML("", false, false)}
      <span class="htx-hdot${h.online ? " on" : ""}" aria-hidden="true"></span>
      <span class="htx-name">${esc(name)}</span>
      ${ip ? `<span class="htx-ip">${esc(ip)}</span>` : ""}
    </div>`;
  }).join("");
  const more = list.length > shown.length
    ? `<div class="htx-more">${esc(I18N.t("section.tree_more_hosts", "还有 {n} 台，可在上方搜索主机名 / IP").replace("{n}", String(list.length - shown.length)))}</div>`
    : "";
  return rows + more;
}

function folderMatchesTreeQ(n, q) {
  if (!q) return true;
  if ((n.name || "").toLowerCase().includes(q)) return true;
  if (treeHostsFor("folder", n.id, q).length) return true;
  return (n.children || []).some(c => folderMatchesTreeQ(c, q));
}

/** 统一树节点：固定「展开列 + 图标列」，叶子也占位，保证层级与图标对齐 */
function hostTreeCaretHTML(id, hasKids, collapsed) {
  if (!hasKids) return `<span class="htx-caret htx-caret-gap" aria-hidden="true"></span>`;
  return `<button type="button" class="htx-caret" data-folder-toggle="${esc(id)}" title="${I18N.t("section.folder_toggle")}" aria-expanded="${collapsed ? "false" : "true"}">${collapsed ? "▸" : "▾"}</button>`;
}

function hostTreeNodeHTML(n, depth, q) {
  if (q && !folderMatchesTreeQ(n, q)) return "";
  const cnt = (HOST_FOLDERS.counts && HOST_FOLDERS.counts[n.id]) || { total: 0, online: 0 };
  const sel = HOST_TREE_MODE === "folder" && CUR_FOLDER === n.id;
  const fav = HOST_TREE_FAVS.indexOf(n.id) >= 0;
  // 名称本身命中搜索词时列出该分组全部主机，否则只列命中的主机
  const nameHit = q && (n.name || "").toLowerCase().includes(q);
  const hostsHere = treeHostsFor("folder", n.id, nameHit ? "" : q);
  const hasKids = (n.children || []).length > 0 || hostsHere.length > 0;
  const collapsed = hostTreeCollapsed(n.id, hostsHere.length, q);
  let kids = "";
  if (hasKids && !collapsed) {
    kids = `<div class="htx-children" role="group">${(n.children || []).map(c => hostTreeNodeHTML(c, depth + 1, q)).join("")}${hostTreeHostRowsHTML(hostsHere)}</div>`;
  }
  return `<div class="htx-folder" data-depth="${depth}">
    <div class="htx-node${sel ? " selected" : ""}${fav ? " has-fav" : ""}${hasKids ? " has-kids" : " is-leaf"}" data-folder-sel="${esc(n.id)}" data-ctx-folder="${esc(n.id)}" role="treeitem" aria-selected="${sel ? "true" : "false"}" tabindex="0">
      ${hostTreeCaretHTML(n.id, hasKids, collapsed)}
      <span class="htx-ico htx-ico-folder" aria-hidden="true"></span>
      <span class="htx-name" title="${esc(n.name)}">${esc(n.name)}</span>
      <span class="htx-count" title="${cnt.online || 0}/${cnt.total || 0}">${cnt.total || 0}</span>
      <span class="htx-acts">
        <button type="button" class="htx-act htx-fav${fav ? " on" : ""}" data-fav-tog="${esc(n.id)}" title="${esc(I18N.t(fav ? "section.fav_remove" : "section.fav_add", fav ? "取消收藏" : "收藏分组"))}">${fav ? "★" : "☆"}</button>
        <button type="button" class="htx-act htx-add" data-folder-add="${esc(n.id)}" title="${I18N.t("section.folder_add_child")}">+</button>
        <button type="button" class="htx-act" data-folder-ren="${esc(n.id)}" title="${I18N.t("section.folder_rename")}">✎</button>
        <button type="button" class="htx-act danger" data-folder-del="${esc(n.id)}" title="${I18N.t("section.folder_delete")}">✕</button>
      </span>
    </div>
    ${kids}
  </div>`;
}

function hostTypeTreeHTML(q) {
  const hosts = LAST_HOSTS || [];
  const map = {};
  hosts.forEach(h => {
    const k = hostTypeKey(h);
    if (!map[k]) map[k] = { total: 0, online: 0 };
    map[k].total++;
    if (h.online) map[k].online++;
  });
  const keys = Object.keys(map).sort((a, b) => a.localeCompare(b));
  const filtered = q ? keys.filter(k => k.toLowerCase().includes(q) || treeHostsFor("type", k, q).length) : keys;
  const allCnt = hosts.length;
  const rootId = "__all__";
  const collapsed = !q && HOST_TREE_COLLAPSED.has(rootId);
  const hasKids = filtered.length > 0;
  const rows = filtered.map(k => {
    const sel = CUR_TYPE === k;
    const tid = "type:" + k;
    const hostsHere = treeHostsFor("type", k, k.toLowerCase().includes(q) ? "" : q);
    const tCollapsed = hostTreeCollapsed(tid, hostsHere.length, q);
    const tKids = hostsHere.length && !tCollapsed
      ? `<div class="htx-children" role="group">${hostTreeHostRowsHTML(hostsHere)}</div>` : "";
    return `<div class="htx-folder"><div class="htx-node${hostsHere.length ? " has-kids" : " is-leaf"}${sel ? " selected" : ""}" data-type-sel="${esc(k)}" role="treeitem" aria-selected="${sel ? "true" : "false"}" tabindex="0">
      ${hostTreeCaretHTML(tid, hostsHere.length > 0, tCollapsed)}
      <span class="htx-ico htx-ico-type" aria-hidden="true"></span>
      <span class="htx-name" title="${esc(k)}">${esc(k)}</span>
      <span class="htx-count">${map[k].total}</span>
      <span class="htx-acts" aria-hidden="true"></span>
    </div>${tKids}</div>`;
  }).join("");
  const kids = (!collapsed && hasKids)
    ? `<div class="htx-children" role="group">${rows}</div>`
    : "";
  return `<div class="htx-folder htx-root" data-depth="0" role="tree">
    <div class="htx-node htx-root-node${CUR_TYPE === "" ? " selected" : ""}${hasKids ? " has-kids" : " is-leaf"}" data-type-sel="" role="treeitem" aria-selected="${CUR_TYPE === "" ? "true" : "false"}" tabindex="0">
      ${hostTreeCaretHTML(rootId, hasKids, collapsed)}
      <span class="htx-ico htx-ico-all" aria-hidden="true"></span>
      <span class="htx-name">${I18N.t("section.all_hosts_tree")}</span>
      <span class="htx-count">${allCnt}</span>
      <span class="htx-acts" aria-hidden="true"></span>
    </div>
    ${kids || (q ? `<div class="htx-empty">${I18N.t("section.type_empty_hint")}</div>` : "")}
  </div>`;
}

function hostAssetTreeHTML(q) {
  const allCnt = (LAST_HOSTS || []).length;
  const ug = (HOST_FOLDERS.counts && HOST_FOLDERS.counts.__ungrouped__) || { total: 0, online: 0 };
  const folders = HOST_FOLDERS.folders || [];
  const rootId = "__all__";
  const showRoot = !q || I18N.t("section.all_hosts_tree").toLowerCase().includes(q)
    || I18N.t("section.uncategorized").toLowerCase().includes(q)
    || folders.some(n => folderMatchesTreeQ(n, q));
  if (!showRoot) return `<div class="htx-empty">${I18N.t("section.folder_empty_hint")}</div>`;

  const ugNameHit = !q || I18N.t("section.uncategorized").toLowerCase().includes(q);
  const ugHosts = treeHostsFor("folder", "__ungrouped__", ugNameHit ? "" : q);
  const showUngrouped = ugNameHit || ugHosts.length > 0;
  const ugCollapsed = hostTreeCollapsed("__ungrouped__", ugHosts.length, q);
  const folderHTML = folders.map(n => hostTreeNodeHTML(n, 1, q)).join("");
  const hasKids = showUngrouped || !!folderHTML;
  const collapsed = !q && HOST_TREE_COLLAPSED.has(rootId);
  let kids = "";
  if (!collapsed && hasKids) {
    // 未分类：系统节点，固定 caret 占位与分组图标列对齐，并与自定义分组用分隔线区分
    const ungrouped = showUngrouped
      ? `<div class="htx-folder"><div class="htx-node htx-ungrouped${ugHosts.length ? " has-kids" : " is-leaf"}${CUR_FOLDER === "__ungrouped__" ? " selected" : ""}" data-folder-sel="__ungrouped__" data-ctx-folder="__ungrouped__" role="treeitem" aria-selected="${CUR_FOLDER === "__ungrouped__" ? "true" : "false"}" tabindex="0">
        ${hostTreeCaretHTML("__ungrouped__", ugHosts.length > 0, ugCollapsed)}
        <span class="htx-ico htx-ico-ungrouped" aria-hidden="true"></span>
        <span class="htx-name">${I18N.t("section.uncategorized")}</span>
        <span class="htx-count">${ug.total || 0}</span>
        <span class="htx-acts" aria-hidden="true"></span>
      </div>${ugHosts.length && !ugCollapsed ? `<div class="htx-children" role="group">${hostTreeHostRowsHTML(ugHosts)}</div>` : ""}</div>`
      : "";
    const sep = (showUngrouped && folderHTML)
      ? `<div class="htx-branch-sep" role="separator" aria-hidden="true"></div>`
      : "";
    kids = `<div class="htx-children" role="group">
      ${ungrouped}
      ${sep}
      ${folderHTML || (!showUngrouped ? `<div class="htx-empty">${I18N.t("section.folder_empty_hint")}</div>` : "")}
    </div>`;
  }
  return `<div class="htx-folder htx-root" data-depth="0" role="tree">
    <div class="htx-node htx-root-node${CUR_FOLDER === "" ? " selected" : ""}${hasKids ? " has-kids" : " is-leaf"}" data-folder-sel="" data-ctx-folder="" role="treeitem" aria-selected="${CUR_FOLDER === "" ? "true" : "false"}" tabindex="0">
      ${hostTreeCaretHTML(rootId, hasKids, collapsed)}
      <span class="htx-ico htx-ico-all" aria-hidden="true"></span>
      <span class="htx-name">${I18N.t("section.all_hosts_tree")}</span>
      <span class="htx-count">${allCnt}</span>
      <span class="htx-acts">
        <button type="button" class="htx-act htx-add" data-folder-add="" title="${I18N.t("section.folder_add_root")}">+</button>
      </span>
    </div>
    ${kids}
  </div>`;
}

function hostTreeHTML() {
  const mode = HOST_TREE_MODE === "type" ? "type" : "folder";
  const q = (HOST_TREE_Q || "").trim().toLowerCase();
  buildHostTreeMap();
  const body = mode === "type" ? hostTypeTreeHTML(q) : hostAssetTreeHTML(q);
  // 搜索行不再常驻：由工具栏放大镜触发，有筛选词时强制保持展开（否则筛选在暗处生效，用户一脸茫然）。
  const searchOpen = HOST_TREE_SEARCH_OPEN || !!q;
  return `<div class="htx-tabs">
      <button type="button" class="htx-tab${mode === "folder" ? " active" : ""}" data-tree-mode="folder">${I18N.t("section.asset_tree")}</button>
      <button type="button" class="htx-tab${mode === "type" ? " active" : ""}" data-tree-mode="type">${I18N.t("section.type_tree")}</button>
      <span class="htx-tab-tools">
        <button type="button" class="htx-tool-btn${searchOpen ? " active" : ""}" data-tree-search-toggle title="${esc(I18N.t(mode === "type" ? "section.type_search_ph" : "section.folder_search_ph"))}" aria-expanded="${searchOpen ? "true" : "false"}">
          <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="11" cy="11" r="7"/><line x1="21" y1="21" x2="16.3" y2="16.3"/></svg>
        </button>
        <button type="button" class="htx-tool-btn" data-folder-refresh title="${I18N.t("section.host_refresh")}">
          <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2"><polyline points="23 4 23 10 17 10"/><polyline points="1 20 1 14 7 14"/><path d="M3.51 9a9 9 0 0 1 14.85-3.36L23 10M1 14l4.64 4.36A9 9 0 0 0 20.49 15"/></svg>
        </button>
        ${mode === "folder" ? `<button type="button" class="htx-tool-btn htx-add-root" data-folder-add="" title="${I18N.t("section.folder_add_root")}">+</button>` : ""}
      </span>
    </div>
    ${searchOpen ? `<div class="htx-tree-search">
      <input type="search" id="hostTreeSearch" class="htx-tree-q" value="${esc(HOST_TREE_Q || "")}"
        placeholder="${esc(mode === "type" ? I18N.t("section.type_search_ph") : I18N.t("section.folder_search_ph"))}" autocomplete="off">
    </div>` : ""}
    <div class="htx-scroll">${hostFavsHTML()}${body}</div>
    <div class="htx-resizer" data-tree-resize role="separator" aria-orientation="vertical" title="${esc(I18N.t("section.tree_resize", "拖动调整宽度，双击自动适配"))}"></div>`;
}

/* ---- 主机树宽度：拖动右缘调整（记住），双击按内容自动适配 ---- */
const HOST_TREE_W_KEY = "aiops_host_tree_w";
const HOST_TREE_W_MIN = 200, HOST_TREE_W_MAX = 560;
function applyHostTreeWidth(w) {
  const layout = $("hostsLayout");
  if (!layout) return;
  if (w) layout.style.setProperty("--htx-tree-w", Math.round(Math.min(HOST_TREE_W_MAX, Math.max(HOST_TREE_W_MIN, w))) + "px");
  else layout.style.removeProperty("--htx-tree-w");
}
function savedHostTreeWidth() {
  try { const v = parseInt(localStorage.getItem(HOST_TREE_W_KEY) || "", 10); return v > 0 ? v : 0; } catch (e) { return 0; }
}
/** 按当前可见节点的完整内容宽度估算树宽（名称 + IP + 缩进 + 计数）。 */
function fitHostTreeWidth() {
  const tree = $("hostTree");
  if (!tree) return;
  let need = 0;
  tree.querySelectorAll(".htx-node").forEach(node => {
    const name = node.querySelector(".htx-name");
    if (!name) return;
    const extra = name.scrollWidth - name.clientWidth;
    need = Math.max(need, node.getBoundingClientRect().width + Math.max(0, extra));
  });
  const w = Math.ceil(need + 24);
  applyHostTreeWidth(w);
  try { localStorage.setItem(HOST_TREE_W_KEY, String(Math.min(HOST_TREE_W_MAX, Math.max(HOST_TREE_W_MIN, w)))); } catch (e) {}
}
function bindHostTreeResizeOnce() {
  if (window._htxResizeBound) return;
  window._htxResizeBound = true;
  document.addEventListener("pointerdown", (e) => {
    const handle = e.target.closest && e.target.closest("[data-tree-resize]");
    if (!handle) return;
    const tree = $("hostTree");
    if (!tree) return;
    e.preventDefault();
    const startX = e.clientX, startW = tree.getBoundingClientRect().width;
    document.body.classList.add("htx-resizing");
    const move = ev => applyHostTreeWidth(startW + ev.clientX - startX);
    const up = () => {
      document.removeEventListener("pointermove", move);
      document.removeEventListener("pointerup", up);
      document.body.classList.remove("htx-resizing");
      try { localStorage.setItem(HOST_TREE_W_KEY, String(Math.round(tree.getBoundingClientRect().width))); } catch (err) {}
    };
    document.addEventListener("pointermove", move);
    document.addEventListener("pointerup", up);
  });
  document.addEventListener("dblclick", (e) => {
    if (e.target.closest && e.target.closest("[data-tree-resize]")) fitHostTreeWidth();
  });
}

function renderHostTree() {
  const el = $("hostTree");
  if (!el) return;
  const focusId = document.activeElement && document.activeElement.id === "hostTreeSearch";
  const caret = focusId ? document.activeElement.selectionStart : null;
  el.innerHTML = hostTreeHTML();
  bindHostTreeResizeOnce();
  applyHostTreeWidth(savedHostTreeWidth());
  const layout = $("hostsLayout");
  if (layout && window.treeCollapsed) {
    const col = window.treeCollapsed("aiops_host_tree");
    layout.classList.toggle("tree-collapsed", !!col);
    const btn = layout.querySelector("[data-tree-toggle]");
    if (btn) {
      btn.textContent = col ? "›" : "‹";
      btn.setAttribute("aria-expanded", col ? "false" : "true");
    }
  }
  if (focusId) {
    const inp = el.querySelector("#hostTreeSearch");
    if (inp) {
      inp.focus();
      try { inp.setSelectionRange(caret, caret); } catch (e) {}
    }
  }
}

function hideHostTreeCtx() {
  const m = document.getElementById("htxCtxMenu");
  if (m) m.remove();
}

function showHostTreeCtx(x, y, folderId) {
  hideHostTreeCtx();
  if (HOST_TREE_MODE !== "folder") return;
  const ungrouped = folderId === "__ungrouped__";
  const menu = document.createElement("div");
  menu.id = "htxCtxMenu";
  menu.className = "htx-ctx";
  menu.style.left = x + "px";
  menu.style.top = y + "px";
  // "选中本组全部主机"对未分组同样有意义：把从没分过组的机器一次勾完再统一归组，
  // 正是批量分组最常见的第一步，所以未分组节点也给菜单（只给这一项）。
  const pickItem = `<button type="button" class="htx-ctx-item" data-ctx="pick" data-id="${esc(folderId || "")}">${esc(I18N.t("section.ctx_pick_hosts", "选中本组全部主机"))}</button>`;
  menu.innerHTML = ungrouped ? pickItem : `
    ${pickItem}
    <button type="button" class="htx-ctx-item" data-ctx="add" data-id="${esc(folderId || "")}">${I18N.t("section.ctx_create_node")}</button>
    ${folderId ? `<button type="button" class="htx-ctx-item" data-ctx="ren" data-id="${esc(folderId)}">${I18N.t("section.ctx_rename_node")}</button>
    <button type="button" class="htx-ctx-item danger" data-ctx="del" data-id="${esc(folderId)}">${I18N.t("section.ctx_delete_node")}</button>` : ""}`;
  document.body.appendChild(menu);
  const rect = menu.getBoundingClientRect();
  if (rect.right > window.innerWidth - 8) menu.style.left = Math.max(8, window.innerWidth - rect.width - 8) + "px";
  if (rect.bottom > window.innerHeight - 8) menu.style.top = Math.max(8, window.innerHeight - rect.height - 8) + "px";
  const close = (e) => {
    if (e && menu.contains(e.target)) return;
    hideHostTreeCtx();
    document.removeEventListener("mousedown", close, true);
  };
  setTimeout(() => document.addEventListener("mousedown", close, true), 0);
  menu.addEventListener("click", async (e) => {
    const item = e.target.closest("[data-ctx]");
    if (!item) return;
    const act = item.getAttribute("data-ctx");
    const id = item.getAttribute("data-id") || "";
    hideHostTreeCtx();
    if (act === "pick") pickHostsInFolder(id);
    else if (act === "add") await hostFolderAdd(id);
    else if (act === "ren") await hostFolderRename(id);
    else if (act === "del") await hostFolderDelete(id);
  });
}

/** 分组增删改之后的统一收尾。
 *
 * 两步缺一不可：
 *   - renderHostTree()：树的数据（HOST_FOLDERS）已经是新的了，立刻重画，用户看到的是
 *     自己刚敲的名字，而不是等一个网络往返；
 *   - refresh(true)：主机行上的分组标签来自 /hosts 的 category，得重新拉。**必须带 true**——
 *     refresh() 有 in-flight 去重（nav.js），而页面本身在定时刷新，不加 force 时十有八九
 *     拿到的是"改名之前就发出的那一次"，于是界面要等下一拍才变。这正是"改了名字得手动
 *     刷新才看得到"的成因。
 */
async function afterHostFolderChange() {
  renderHostTree();
  // 作废差量缓存：分组信息已经进了渲染键，这里再显式清一次，是为了不依赖"服务端这一次
  // 一定把新值返回来"的时序——即使回读慢一拍，下一拍也一定是全量重画而不是差量补丁。
  invalidateHostRenderCache();
  await refresh(true);
}

async function hostFolderAdd(parentId) {
  const flat = flattenHostFolders(HOST_FOLDERS.folders || []);
  const parent = parentId ? flat.find(x => x.id === parentId) : null;
  const res = await promptFolderName({
    title: parentId ? I18N.t("section.folder_add_child") : I18N.t("section.folder_add_root"),
    parentPath: parent ? parent.path : "",
    defaultValue: "",
    placeholder: I18N.t("section.folder_name_ph")
  });
  if (!res || !String(res.name || "").trim()) return;
  const name = res.name;
  try {
    const r = await fetch(`${API}/host-folders`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ parent_id: parentId || "", name: String(name).trim() })
    });
    if (!r.ok) {
      const e = await r.json().catch(() => ({}));
      toast(e.error || I18N.t("toast.update_failed2"), "err");
      return;
    }
    toast(I18N.t("toast.folder_saved"), "ok");
    // 新建节点时展开父级；根节点挂在「全部主机」下
    HOST_TREE_COLLAPSED.delete(parentId || "__all__");
    persistHostTreeCollapsed();
    await loadHostFolders();
    await afterHostFolderChange();
  } catch (e) { toast(I18N.t("toast.update_failed") + e, "err"); }
}

/** 收集 id 自身及其所有后代——它们不能成为自己的上级（会形成环）。 */
function folderSubtreeIds(folders, id) {
  const hit = [];
  const walk = (list, inside) => {
    (list || []).forEach(n => {
      const now = inside || n.id === id;
      if (now) hit.push(n.id);
      walk(n.children || [], now);
    });
  };
  walk(folders || [], false);
  return new Set(hit);
}

/** 当前分组的父级 id（顶层返回 ""）。 */
function folderParentId(folders, id) {
  let found = "";
  const walk = (list, parent) => {
    (list || []).forEach(n => {
      if (n.id === id) found = parent;
      walk(n.children || [], n.id);
    });
  };
  walk(folders || [], "");
  return found;
}

async function hostFolderRename(id) {
  const folders = HOST_FOLDERS.folders || [];
  const flat = flattenHostFolders(folders);
  const cur = flat.find(x => x.id === id);
  const parentPath = cur && cur.path.includes(" / ")
    ? cur.path.slice(0, cur.path.lastIndexOf(" / "))
    : "";
  // 可选的新上级：排掉自己和自己的后代，否则就是把一棵子树挂到它自己里面。
  const banned = folderSubtreeIds(folders, id);
  const parentOptions = [{ id: "", path: I18N.t("section.folder_root_level") }]
    .concat(flat.filter(f => !banned.has(f.id)).map(f => ({ id: f.id, path: f.path })));
  const curParent = folderParentId(folders, id);
  const res = await promptFolderName({
    title: I18N.t("section.folder_rename"),
    parentPath,
    defaultValue: cur ? cur.name : "",
    placeholder: I18N.t("section.folder_name_ph"),
    parentOptions,
    currentParentId: curParent
  });
  if (!res || !String(res.name || "").trim()) return;
  const body = { name: String(res.name).trim() };
  // 只有真的改了层级才带 parent_id：没改就别让后端白写一次配置。
  if (res.parentId !== undefined && res.parentId !== curParent) body.parent_id = res.parentId;
  try {
    const r = await fetch(`${API}/host-folders/${encodeURIComponent(id)}`, {
      method: "PATCH", headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    });
    if (!r.ok) {
      const e = await r.json().catch(() => ({}));
      toast(e.error || I18N.t("toast.update_failed2"), "err");
      return;
    }
    toast(I18N.t("toast.folder_saved"), "ok");
    await loadHostFolders();
    await afterHostFolderChange();
  } catch (e) { toast(I18N.t("toast.update_failed") + e, "err"); }
}

/** 主机分组专用轻量弹窗（不用 AI 反馈那套大弹层） */
function promptFolderName(opts) {
  opts = opts || {};
  return new Promise(resolve => {
    const existing = document.getElementById("htxFolderDlgMask");
    if (existing) existing.remove();
    const mask = document.createElement("div");
    mask.id = "htxFolderDlgMask";
    mask.className = "mask htx-dlg-mask show";
    const parentPath = opts.parentPath || "";
    // 上级分组下拉：只有"重命名/改层级"会传 parentOptions；新建分组仍然只显示父级路径。
    const parentOptions = opts.parentOptions || null;
    const parentSelectHTML = parentOptions
      ? `<label class="htx-dlg-label" for="htxDlgParent">${esc(I18N.t("section.folder_parent"))}</label>
         <select id="htxDlgParent" class="htx-dlg-input htx-dlg-select">${
           parentOptions.map(o => `<option value="${esc(o.id)}"${o.id === (opts.currentParentId || "") ? " selected" : ""}>${esc(o.path)}</option>`).join("")
         }</select>`
      : "";
    mask.innerHTML = `
      <div class="htx-dlg" role="dialog" aria-modal="true" aria-labelledby="htxDlgTitle">
        <div class="htx-dlg-head">
          <h2 id="htxDlgTitle">${esc(opts.title || I18N.t("section.folder_add_root"))}</h2>
          <button type="button" class="htx-dlg-x" data-htx-dlg="cancel" aria-label="${esc(I18N.t("ui.close","关闭"))}">✕</button>
        </div>
        <div class="htx-dlg-body">
          ${(!parentOptions && parentPath) ? `<div class="htx-dlg-path" title="${esc(parentPath)}"><span class="htx-dlg-path-k">${esc(I18N.t("section.folder_parent"))}</span><span class="htx-dlg-path-v">${esc(parentPath)}</span></div>` : ""}
          ${parentSelectHTML}
          <label class="htx-dlg-label" for="htxDlgInput">${esc(I18N.t("section.folder_name"))}</label>
          <input type="text" id="htxDlgInput" class="htx-dlg-input" maxlength="48"
            placeholder="${esc(opts.placeholder || I18N.t("section.folder_name_ph"))}"
            value="${esc(opts.defaultValue || "")}" autocomplete="off" spellcheck="false">
          <div class="htx-dlg-hint">${esc(I18N.t("section.folder_name_hint"))}</div>
          <div class="htx-dlg-err" id="htxDlgErr" hidden></div>
        </div>
        <div class="htx-dlg-foot">
          <button type="button" class="btn" data-htx-dlg="cancel">${esc(I18N.t("ui.cancel","取消"))}</button>
          <button type="button" class="btn primary" data-htx-dlg="ok">${esc(I18N.t("ui.save","保存"))}</button>
        </div>
      </div>`;
    document.body.appendChild(mask);
    const input = mask.querySelector("#htxDlgInput");
    const err = mask.querySelector("#htxDlgErr");
    let done = false;
    const finish = (v) => {
      if (done) return;
      done = true;
      document.removeEventListener("keydown", onKey, true);
      mask.remove();
      resolve(v);
    };
    const submit = () => {
      const v = (input.value || "").trim();
      if (!v) {
        err.hidden = false;
        err.textContent = I18N.t("section.folder_name_required");
        input.focus();
        return;
      }
      if (/[\\/]/.test(v)) {
        err.hidden = false;
        err.textContent = I18N.t("section.folder_name_slash");
        input.focus();
        return;
      }
      const psel = mask.querySelector("#htxDlgParent");
      finish({ name: v, parentId: psel ? psel.value : undefined });
    };
    const onKey = (e) => {
      if (e.key === "Escape") { e.preventDefault(); finish(null); }
      else if (e.key === "Enter") { e.preventDefault(); submit(); }
    };
    mask.addEventListener("click", (e) => {
      const act = e.target.closest("[data-htx-dlg]");
      if (!act) {
        if (e.target === mask) finish(null);
        return;
      }
      if (act.getAttribute("data-htx-dlg") === "ok") submit();
      else finish(null);
    });
    document.addEventListener("keydown", onKey, true);
    setTimeout(() => { input.focus(); input.select(); }, 30);
  });
}

async function hostFolderDelete(id) {
  const flat = flattenHostFolders(HOST_FOLDERS.folders || []);
  const cur = flat.find(x => x.id === id);
  const ok = typeof uiConfirm === "function"
    ? await uiConfirm({
        title: I18N.t("ui.delete", "删除"),
        message: I18N.t("section.folder_delete_confirm") + (cur ? cur.path : id),
        tone: "danger"
      })
    : confirm(I18N.t("section.folder_delete_confirm") + (cur ? cur.path : id));
  if (!ok) return;
  try {
    const r = await fetch(`${API}/host-folders/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (!r.ok) {
      const e = await r.json().catch(() => ({}));
      toast(e.error || I18N.t("toast.delete_failed"), "err");
      return;
    }
    // Clear selection if the current folder is the deleted node or under it.
    const match = hostFolderMatchSet(id);
    if (CUR_FOLDER === id || (match && match.has(CUR_FOLDER))) setCurFolder("");
    // 指向被删分组（含子分组）的收藏一并清掉，否则固定区里留着幽灵行。
    HOST_TREE_FAVS = HOST_TREE_FAVS.filter(x => x !== id && !(match && match.has(x)));
    persistHostTreeFavs();
    toast(I18N.t("toast.folder_deleted"), "ok");
    await loadHostFolders();
    await afterHostFolderChange();
  } catch (e) { toast(I18N.t("toast.deleted") + ": " + e, "err"); }
}

function bindHostTreeOnce() {
  const tree = $("hostTree");
  if (!tree || tree.dataset.bound) return;
  tree.dataset.bound = "1";
  let _hostTreeSearchTimer = null;
  tree.addEventListener("input", (e) => {
    if (e.target && e.target.id === "hostTreeSearch") {
      HOST_TREE_Q = e.target.value || "";
      if (_hostTreeSearchTimer) { clearTimeout(_hostTreeSearchTimer); _hostTreeSearchTimer = null; }
      // 清空立即重建；输入防抖 250ms，避免每键全量重建树
      if (!(HOST_TREE_Q || "").trim()) {
        renderHostTree();
        return;
      }
      _hostTreeSearchTimer = setTimeout(() => {
        _hostTreeSearchTimer = null;
        renderHostTree();
      }, 250);
    }
  });
  tree.addEventListener("contextmenu", (e) => {
    const node = e.target.closest("[data-ctx-folder]");
    if (!node || HOST_TREE_MODE !== "folder") return;
    e.preventDefault();
    showHostTreeCtx(e.clientX, e.clientY, node.getAttribute("data-ctx-folder") || "");
  });
  // 收藏行是 role=button 的 div：Enter 触发跳转，键盘用户才进得去。
  tree.addEventListener("keydown", (e) => {
    if (e.key !== "Enter") return;
    const fav = e.target.closest && e.target.closest("[data-fav-sel], [data-host-open]");
    if (fav) { e.preventDefault(); fav.click(); }
  });
  tree.addEventListener("click", async (e) => {
    const modeBtn = e.target.closest("[data-tree-mode]");
    if (modeBtn) {
      setHostTreeMode(modeBtn.getAttribute("data-tree-mode"));
      HOST_TREE_Q = "";
      renderHosts(LAST_HOSTS);
      return;
    }
    if (e.target.closest("[data-folder-refresh]")) {
      e.stopPropagation();
      if (typeof refresh === "function") refresh();
      return;
    }
    if (e.target.closest("[data-tree-search-toggle]")) {
      e.stopPropagation();
      const open = HOST_TREE_SEARCH_OPEN || !!(HOST_TREE_Q || "").trim();
      HOST_TREE_SEARCH_OPEN = !open;
      // 收起时顺手清掉筛选词：回到完整树，避免"搜索行不见了但树还被过滤着"
      if (!HOST_TREE_SEARCH_OPEN && HOST_TREE_Q) HOST_TREE_Q = "";
      renderHostTree();
      if (HOST_TREE_SEARCH_OPEN) {
        const inp = tree.querySelector("#hostTreeSearch");
        if (inp) inp.focus();
      }
      return;
    }
    const favTog = e.target.closest("[data-fav-tog]");
    if (favTog) { e.stopPropagation(); toggleHostFav(favTog.getAttribute("data-fav-tog") || ""); return; }
    const favDel = e.target.closest("[data-fav-del]");
    if (favDel) { e.stopPropagation(); toggleHostFav(favDel.getAttribute("data-fav-del") || ""); return; }
    const favSel = e.target.closest("[data-fav-sel]");
    if (favSel) {
      // 收藏跳转：选中分组并把祖先链全部展开，目标一眼可见
      const id = favSel.getAttribute("data-fav-sel") || "";
      HOST_TREE_Q = "";
      HOST_TREE_SEARCH_OPEN = false;
      HOST_TREE_COLLAPSED.delete("__all__");
      hostFolderAncestorIds(id).forEach(a => HOST_TREE_COLLAPSED.delete(a));
      persistHostTreeCollapsed();
      setCurFolder(id);
      renderHosts(LAST_HOSTS);
      return;
    }
    const add = e.target.closest("[data-folder-add]");
    if (add) { e.stopPropagation(); await hostFolderAdd(add.getAttribute("data-folder-add")); return; }
    const ren = e.target.closest("[data-folder-ren]");
    if (ren) { e.stopPropagation(); await hostFolderRename(ren.getAttribute("data-folder-ren")); return; }
    const del = e.target.closest("[data-folder-del]");
    if (del) { e.stopPropagation(); await hostFolderDelete(del.getAttribute("data-folder-del")); return; }
    const tog = e.target.closest("[data-folder-toggle]");
    if (tog) {
      e.preventDefault();
      e.stopPropagation();
      const id = tog.getAttribute("data-folder-toggle");
      if (!id) return;
      const nowCollapsed = tog.getAttribute("aria-expanded") === "false";
      if (nowCollapsed) { HOST_TREE_COLLAPSED.delete(id); HOST_TREE_EXPANDED.add(id); }
      else { HOST_TREE_COLLAPSED.add(id); HOST_TREE_EXPANDED.delete(id); }
      persistHostTreeCollapsed();
      renderHostTree();
      return;
    }
    const hostRow = e.target.closest("[data-host-open]");
    if (hostRow) {
      e.preventDefault();
      if (typeof openDetail === "function") openDetail(hostRow.getAttribute("data-host-open"), hostRow.getAttribute("data-host-name") || "");
      return;
    }
    const typeSel = e.target.closest("[data-type-sel]");
    if (typeSel) {
      setCurType(typeSel.getAttribute("data-type-sel") || "");
      renderHosts(LAST_HOSTS);
      return;
    }
    const sel = e.target.closest("[data-folder-sel]");
    if (sel) {
      setCurFolder(sel.getAttribute("data-folder-sel") || "");
      renderHosts(LAST_HOSTS);
    }
  });
}

function bindHostsToolbarOnce() {
  if (window._htxToolbarBound) return;
  window._htxToolbarBound = true;
  document.addEventListener("click", (e) => {
    const moreBtn = e.target.closest("#htxMoreBtn");
    const menu = $("htxMoreMenu");
    const wrap = $("htxMoreWrap");
    if (moreBtn && menu) {
      menu.hidden = !menu.hidden;
      return;
    }
    if (menu && wrap && !wrap.contains(e.target)) menu.hidden = true;
  });
}

/** Sort key for host IP: IPv4 numeric → IPv6 → other → empty. */
function hostIPSortKey(ip) {
  const s = String(ip || "").trim();
  if (!s) return { family: 9, key: "" };
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(s);
  if (m) {
    const parts = [+m[1], +m[2], +m[3], +m[4]];
    if (parts.every(n => n >= 0 && n <= 255)) {
      return { family: 4, key: parts.map(n => String(n).padStart(3, "0")).join(".") };
    }
  }
  if (s.includes(":")) return { family: 6, key: s.toLowerCase() };
  return { family: 8, key: s.toLowerCase() };
}

function compareHostsByIP(a, b) {
  const ka = hostIPSortKey(a && a.ip);
  const kb = hostIPSortKey(b && b.ip);
  if (ka.family !== kb.family) return ka.family - kb.family;
  if (ka.key < kb.key) return -1;
  if (ka.key > kb.key) return 1;
  return String((a && (a.hostname || a.id)) || "").localeCompare(String((b && (b.hostname || b.id)) || ""));
}

function renderHosts(hosts) {
  // Keep LAST_HOSTS / _cachedHosts / HOST_META coherent for Automation & other pages.
  if (typeof syncHostCache === "function") syncHostCache(hosts);
  else {
    LAST_HOSTS = hosts;
    HOST_META = hosts.map(h => ({ id: h.id, hostname: h.hostname }));
    window._cachedHosts = hosts;
  }
  if (DEFAULT_EMPTY === null && $("empty")) DEFAULT_EMPTY = $("empty").innerHTML;
  const countEl = $("hostsCount");
  if (countEl) countEl.textContent = hosts.length;
  const navHosts = $("navHosts");
  if (navHosts) navHosts.textContent = hosts.length;

  bindHostTreeOnce();
  bindHostsToolbarOnce();
  bindHostBatchOnce();
  renderHostBatchBar();
  renderHostTree();

  if (!LAST_RENDER_KEY) {
    try {
      const s = localStorage.getItem("aiops_collapsed");
      if (s) {
        const arr = JSON.parse(s);
        const cats = [...new Set(hosts.map(h => h.category || I18N.t("section.uncategorized")))];
        if (Array.isArray(arr) && arr.length > 0 && cats.length > 0 && cats.every(c => arr.includes(c))) {
          localStorage.removeItem("aiops_collapsed");
        }
      }
    } catch (e) {}
  }

  const groupsEl = $("groups"), empty = $("empty"), pager = $("pager");
  if (!groupsEl || !empty || !pager) return;
  const dupBar = $("hostDupBar");
  if (dupBar) dupBar.innerHTML = dupBannerHTML();
  const crumb = $("hostsCrumb");
  if (crumb) crumb.textContent = currentHostsCrumb();

  // Active keyword searches all hosts (ignore left-tree folder/type scope).
  // Empty query keeps the current tree selection. Status filter still applies.
  const searchQ = normalizeHostSearchText(HOST_SEARCH);
  const searchActive = !!searchQ;
  const matchSet = (!searchActive && HOST_TREE_MODE === "folder") ? hostFolderMatchSet(CUR_FOLDER) : null;
  let shown = hosts.filter(h => {
    if (!searchActive) {
      if (HOST_TREE_MODE === "type") {
        if (!hostInTypeFilter(h)) return false;
      } else if (!hostInFolderFilter(h, matchSet)) {
        return false;
      }
    }
    if (HOST_FILTER === "online" && !h.online) return false;
    if (HOST_FILTER === "offline" && h.online) return false;
    if (HOST_FILTER === "outdated" && !(typeof hostAgentOutdated === "function" && hostAgentOutdated(h))) return false;
    if (!hostMatchesSearch(h, searchQ)) return false;
    return true;
  });

  if (HOST_SORT === "cpu") {
    shown.sort((a, b) => (b.latest?.cpu_percent || 0) - (a.latest?.cpu_percent || 0));
  } else if (HOST_SORT === "mem") {
    shown.sort((a, b) => (b.latest?.mem_percent || 0) - (a.latest?.mem_percent || 0));
  } else if (HOST_SORT === "recent") {
    shown.sort((a, b) => (b.last_seen || 0) - (a.last_seen || 0));
  } else if (HOST_SORT === "name") {
    shown.sort((a, b) => (a.hostname || a.id).localeCompare(b.hostname || b.id));
  } else {
    // Default: IP ascending (card + list). Numeric IPv4; IPv6 after; empty last.
    shown.sort(compareHostsByIP);
  }

  if (countEl) countEl.textContent = shown.length;

  if (!hosts.length) {
    invalidateHostRenderCache();
    groupsEl.innerHTML = ""; pager.innerHTML = ""; empty.style.display = "block"; empty.innerHTML = DEFAULT_EMPTY;
    return;
  }
  if (!shown.length) {
    // Must invalidate: otherwise clearing search can early-return on a stale
    // LAST_RENDER_KEY while #groups is still empty from this no-match path.
    invalidateHostRenderCache();
    groupsEl.innerHTML = ""; pager.innerHTML = ""; empty.style.display = "block"; empty.textContent = I18N.t("empty.no_host_match");
    return;
  }
  empty.style.display = "none";

  const isList = HOST_VIEW === "list";
  const isMobile = window.innerWidth <= 480;
  const PAGINATION_THRESHOLD = isMobile ? (isList ? 20 : 10) : (isList ? 50 : 30);
  const pageSize = isList ? 50 : HOST_PAGE_SIZE;
  const shouldPaginate = shown.length > PAGINATION_THRESHOLD;
  let pageHosts, pages;
  if (shouldPaginate) {
    pages = Math.ceil(shown.length / pageSize);
    if (HOST_PAGE > pages) HOST_PAGE = pages;
    if (HOST_PAGE < 1) HOST_PAGE = 1;
    pageHosts = shown.slice((HOST_PAGE - 1) * pageSize, HOST_PAGE * pageSize);
  } else {
    HOST_PAGE = 1; pages = 1;
    pageHosts = shown;
  }

  const render = isList ? hostRow : hostCard;
  const wrapCls = isList ? "host-list" : "grid";
  const filterKey = searchActive
    ? ("q:" + searchQ)
    : (HOST_TREE_MODE === "type" ? ("t:" + CUR_TYPE) : ("f:" + CUR_FOLDER));
  // Include filter/sort/search so incremental update never skips a real list change.
  // 缓存键必须覆盖"这一屏画出来的每一样东西"，否则命中缓存时走的是 updateHostCard，
  // 而它只补在线状态与 CPU/内存/磁盘三个数值——**分组标签它不管**。
  // 于是改分组（单台/批量）或改分组名之后，主机列表上的分组还是旧的：数据早就回来了，
  // 只是没人重画。分组信息全在 folder_path/category 里，直接进键，代价是每屏 ≤50 次取值。
  const folderSig = pageHosts.map(h => (h.folder_id || "") + ":" + (h.folder_path || h.category || "")).join(",");
  const newKey = pageHosts.map(h => h.id).join(",") + "|" + HOST_VIEW + "|" + HOST_PAGE + "|" + filterKey + "|" + HOST_TREE_MODE + "|" + HOST_FILTER + "|" + HOST_SORT
    + "|sel:" + (HOST_SELECT_MODE ? "1" : "0") + ":" + HOST_SELECTED.size
    + "|grp:" + folderSig;
  if (LAST_RENDER_KEY === newKey && Object.keys(HOST_DOM_CACHE).length > 0) {
    // Same page layout: re-render exactly the hosts whose data changed.
    // updateHostCard only patched online state and the CPU / memory / disk
    // numbers, and list rows have none of its hooks — so rows never updated and
    // cards kept stale GPU / per-disk / agent / status details.
    pageHosts.forEach(h => {
      const c = HOST_DOM_CACHE[h.id];
      if (!c || !c.element || !c.element.isConnected) return;
      let sig;
      try { sig = JSON.stringify(h); } catch (_) { sig = String(Math.random()); }
      if (c.sig === sig) return;
      const tmp = document.createElement("div");
      tmp.innerHTML = render(h);
      const el = tmp.firstElementChild;
      if (el) { c.element.replaceWith(el); c.element = el; }
      c.sig = sig;
      c.data = h;
    });
    renderPager(pages, shown.length);
    renderHostTree();
    return;
  }
  LAST_RENDER_KEY = newKey;

  // 选中节点下扁平展示（卡片/列表），不再按路径二次分组
  const head = isList ? hostListHeader() : "";
  groupsEl.innerHTML = `<div class="group htx-flat"><div class="${wrapCls}">${head}${pageHosts.map(render).join("")}</div></div>`;
  buildHostCache();
  renderPager(pages, shown.length);
}

function renderPager(pages, total) {
  const pager = $("pager");
  if (!pager) return;
  if (pages <= 1) { pager.innerHTML = `<span class="pinfo">${I18N.t("section.pager_total", "共")} ${total} ${I18N.t("section.pager_hosts", "台")}</span>`; return; }
  let btns = `<button ${HOST_PAGE === 1 ? "disabled" : ""} data-pg="prev">‹</button>`;
  for (let i = 1; i <= pages; i++) {
    if (i === 1 || i === pages || Math.abs(i - HOST_PAGE) <= 1) {
      btns += `<button class="${i === HOST_PAGE ? "active" : ""}" data-pg="${i}">${i}</button>`;
    } else if (Math.abs(i - HOST_PAGE) === 2) {
      btns += `<span class="pinfo">…</span>`;
    }
  }
  btns += `<button ${HOST_PAGE === pages ? "disabled" : ""} data-pg="next">›</button>`;
  btns += `<span class="pinfo">${I18N.t("section.pager_total", "共")} ${total} ${I18N.t("section.pager_hosts", "台")} · ${HOST_PAGE}/${pages}</span>`;
  pager.innerHTML = btns;
}

/* ---------- 主机操作 ---------- */
async function delHost(id, name) {
  const msg = `${I18N.t("valid.confirm_delete_host_prefix")}${I18N.t("ui.delete")}「${name}」？\n若该主机 Agent 仍在运行，约 60 ${I18N.t("time.sec")}后会重新出现。`;
  const ok = typeof uiConfirm === "function"
    ? await uiConfirm({
        title: I18N.t("ui.delete", "删除"),
        message: msg,
        tone: "danger"
      })
    : confirm(msg);
  if (!ok) return;
  try {
    const r = await fetch(`${API}/hosts/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (r.ok) { toast(I18N.t("toast.host_deleted"), "ok"); refresh(); } else { toast(I18N.t("toast.delete_failed"), "err"); }
  } catch (e) { toast(I18N.t("toast.deleted") + ": " + e, "err"); }
}

async function editCategory(id, cur) {
  const flat = flattenHostFolders(HOST_FOLDERS.folders || []);
  const options = [{ id: "__ungrouped__", path: I18N.t("section.uncategorized") }]
    .concat(flat.map(f => ({ id: f.id, path: f.path })));
  const host = (LAST_HOSTS || []).find(h => h.id === id);
  const curFid = (host && host.folder_id) || "__ungrouped__";
  const folderId = await promptMoveFolder({
    hostname: (host && host.hostname) || id,
    options,
    currentId: curFid
  });
  if (folderId === null) return;
  // 报错要说清楚是哪一步、服务端说了什么。原来这里失败只弹一句"修改失败"：
  // 403（反代把 Origin/Host 弄拧了）、404/405（面板版本过旧）、400（分组已被删）
  // 这三种情况的排查方向完全不同，一句笼统的失败等于把人留在原地。
  // 与批量改分组保持同一套处理（见 hostBatchMoveFolder）。
  try {
    const r = await fetch(`${API}/hosts/${encodeURIComponent(id)}/folder`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ folder_id: folderId })
    });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) {
      console.error("[aiops] set folder failed", r.status, body, { id, folderId });
      if (r.status === 404 || r.status === 405) { toast(endpointUnavailableMsg(r.status, r), "err"); return; }
      toast(I18N.t("toast.update_failed2") + "：" + (body.error || `HTTP ${r.status}`), "err");
      return;
    }
  } catch (e) {
    console.error("[aiops] set folder request error", e);
    toast(I18N.t("toast.update_failed") + e, "err");
    return;
  }
  toast(I18N.t("toast.category_updated"), "ok");
  try {
    await loadHostFolders();
    await afterHostFolderChange();
  } catch (e) {
    // 已经改成了，只是界面没跟上——别再报一次"失败"。
    console.error("[aiops] set folder refresh failed", e);
    toast(I18N.t("toast.saved_need_refresh", "已更新，界面刷新失败，请手动刷新页面"), "info");
  }
}

function promptMoveFolder(opts) {
  opts = opts || {};
  const options = opts.options || [];
  return new Promise(resolve => {
    const existing = document.getElementById("htxFolderDlgMask");
    if (existing) existing.remove();
    const mask = document.createElement("div");
    mask.id = "htxFolderDlgMask";
    mask.className = "mask htx-dlg-mask show";
    const optsHtml = options.map(o =>
      `<option value="${esc(o.id)}"${o.id === opts.currentId ? " selected" : ""}>${esc(o.path)}</option>`
    ).join("");
    mask.innerHTML = `
      <div class="htx-dlg" role="dialog" aria-modal="true" aria-labelledby="htxDlgTitle">
        <div class="htx-dlg-head">
          <h2 id="htxDlgTitle">${esc(I18N.t("section.set_folder"))}</h2>
          <button type="button" class="htx-dlg-x" data-htx-dlg="cancel" aria-label="${esc(I18N.t("ui.close","关闭"))}">✕</button>
        </div>
        <div class="htx-dlg-body">
          <div class="htx-dlg-path"><span class="htx-dlg-path-k">${esc(I18N.t("section.host_short"))}</span><span class="htx-dlg-path-v">${esc(opts.hostname || "")}</span></div>
          <label class="htx-dlg-label" for="htxDlgSelect">${esc(I18N.t("section.folder_name"))}</label>
          <select id="htxDlgSelect" class="htx-dlg-input htx-dlg-select">${optsHtml}</select>
          <div class="htx-dlg-hint">${esc(I18N.t("section.set_folder_hint"))}</div>
        </div>
        <div class="htx-dlg-foot">
          <button type="button" class="btn" data-htx-dlg="cancel">${esc(I18N.t("ui.cancel","取消"))}</button>
          <button type="button" class="btn primary" data-htx-dlg="ok">${esc(I18N.t("ui.save","保存"))}</button>
        </div>
      </div>`;
    document.body.appendChild(mask);
    const sel = mask.querySelector("#htxDlgSelect");
    let done = false;
    const finish = (v) => {
      if (done) return;
      done = true;
      document.removeEventListener("keydown", onKey, true);
      mask.remove();
      resolve(v);
    };
    const onKey = (e) => {
      if (e.key === "Escape") { e.preventDefault(); finish(null); }
      else if (e.key === "Enter") { e.preventDefault(); finish(sel.value); }
    };
    mask.addEventListener("click", (e) => {
      const act = e.target.closest("[data-htx-dlg]");
      if (!act) {
        if (e.target === mask) finish(null);
        return;
      }
      if (act.getAttribute("data-htx-dlg") === "ok") finish(sel.value);
      else finish(null);
    });
    document.addEventListener("keydown", onKey, true);
    setTimeout(() => sel.focus(), 30);
  });
}

/* ---------- 主机趋势弹窗 ---------- */
let DETAIL_HOST_ID = '';
let DETAIL_HOST_NAME = '';
let DETAIL_TIME_RANGE = 1; // hours: 1/3/6/12/24/72/168/336（默认 1 小时）
let DETAIL_CUSTOM = null;   // {from,to} unix seconds — set when a custom range is active
let DETAIL_SAMPLES = [];
let DETAIL_LOAD_SEQ = 0;
/** Frozen query window for the open detail session (reduces now-drift on re-click). */
let DETAIL_ANCHOR = null; // { hostId, rangeH, from, to } | null
let DETAIL_SHARED_FC = null; // shared enrich result for current load

// 告警阈值：趋势图上的虚线就是这些值。取一次缓存整页，失败（例如 viewer 角色拿不到
// /config）就退回"不画阈值线"，绝不因为拿不到阈值而让整张图不出来。
//
// 为什么值得多一次请求：一条曲线告诉你"现在是 78%"，只有把 80/90 的线画在同一张图上，
// 它才同时回答了"离触发还有多远"。否则读表的人得记住阈值页面里的数字，或者干脆等告警
// 自己响——那就不是趋势图该有的用法。
// Cached for 5 minutes after a SUCCESSFUL load. It used to be marked "tried"
// before the request, so one aborted (navigated away) or failed fetch disabled
// threshold lines for the rest of the session. The shared request does not take
// a per-chart abort signal for the same reason.
let DETAIL_THRESHOLDS = null;
let DETAIL_THRESHOLDS_AT = 0;
let DETAIL_THRESHOLDS_PENDING = null;
async function loadDetailThresholds(_signal) {
  if (DETAIL_THRESHOLDS_AT && Date.now() - DETAIL_THRESHOLDS_AT < 5 * 60 * 1000) return DETAIL_THRESHOLDS;
  if (DETAIL_THRESHOLDS_PENDING) return DETAIL_THRESHOLDS_PENDING;
  DETAIL_THRESHOLDS_PENDING = (async () => {
    try {
      const r = await fetch(`${API}/config`, { credentials: "same-origin" });
      if (!r.ok) return DETAIL_THRESHOLDS;
      const cfg = await r.json();
      DETAIL_THRESHOLDS = (cfg && cfg.thresholds) || null;
      DETAIL_THRESHOLDS_AT = Date.now();
    } catch (_) { /* 阈值线是锦上添花，拿不到就不画（下次再试） */ }
    return DETAIL_THRESHOLDS;
  })();
  try { return await DETAIL_THRESHOLDS_PENDING; } finally { DETAIL_THRESHOLDS_PENDING = null; }
}

// 统一的时间跨度控件渲染函数（主机图表和监控图表共用）
// 快捷时间跨度（小时）：1/3/6/12 小时 + 1/3/7/14 天（+ 自定义，由各视图单独渲染）
const CHART_SPANS = [1, 3, 6, 12, 24, 72, 168, 336];
function historySourceHintText(src) {
  switch (String(src || "").toLowerCase()) {
    case "ram": return I18N.t("section.history_ram_only", "仅内存缓存，重启后变短");
    case "ram-fallback":
    case "vm_miss": return I18N.t("section.history_vm_miss", "时序库暂无数据，仅内存缓存");
    case "vm+ram":
    case "vm":
    case "mixed": return I18N.t("section.history_vm", "持久化时序");
    default: return "";
  }
}
// historySourceBanner：把「这条曲线其实来自内存回退」提升成警告条。
//
// 这个信息以前只作为灰色小字拼在「采样点 288 · 粒度 5分钟聚合」后面，读起来和普通
// 元信息没有区别。但它描述的是一个**数据在流失**的状态：内存里的 5 分钟历史有 30 天，
// 所以只要进程不重启，曲线看着是完整的；一旦重启，这段历史就永远没了——用户看到的
// 就是「发版后曲线只剩重启之后」。这条状态必须在它还能被挽救的时候被看见。
// historyReasonText：把服务端给出的**具体**原因翻成一句能指导下一步的话。
// 「查询失败 / 熔断 / 窗口为空」三者的处置方向完全不同——前两个查读路径，第三个查
// 写入路径。原来把三种并列写在一句里，等于让用户自己猜。
function historyReasonText(reason) {
  switch (String(reason || "")) {
    case "read_breaker":
      return I18N.t("section.history_reason_breaker", "读路径断路器已打开：此前连续查询失败，冷却后会自动重试");
    case "query_error":
      return I18N.t("section.history_reason_query", "查询时序库失败：地址不可达 / 超时 / 返回非 200");
    case "empty_window":
      return I18N.t("section.history_reason_empty", "时序库已应答，但该时间窗内没有数据——问题在写入侧，不是查询");
    case "vm_disabled":
      return I18N.t("section.history_reason_disabled", "未启用持久化时序库（VictoriaMetrics）");
    default:
      return "";
  }
}
function historySourceBanner(src, reason) {
  const v = String(src || "").toLowerCase();
  if (v !== "ram-fallback" && v !== "vm_miss" && v !== "ram") return "";
  const why = historyReasonText(reason) || (v === "ram"
    ? I18N.t("section.history_ram_only_why", "未启用持久化时序库（VictoriaMetrics）")
    : I18N.t("section.history_vm_miss_why", "持久化时序库没有返回数据"));
  return `<div class="hint warn history-src-warn">${esc(why)}。` +
    I18N.t("section.history_ram_risk", "当前曲线来自内存缓存，服务重启后这段历史会全部消失") +
    ` <a href="#" data-history-diag="1">${I18N.t("section.history_diag", "查看时序库健康")}</a>` +
    `</div>`;
}
// 点开「查看时序库健康」：就地把 /vm/diagnostics 的结论展开在警告条里。
// 刻意不跳页、不弹窗——用户正盯着这张缺数据的图，答案应该出现在图旁边。
async function openHistoryDiagnostics(anchorEl) {
  if (!anchorEl) return;
  const box = anchorEl.closest(".history-src-warn");
  if (!box) return;
  anchorEl.textContent = I18N.t("common.loading", "加载中…");
  try {
    const d = await fetch(`${API}/vm/diagnostics`, { credentials: "same-origin" }).then(r => r.json());
    const at = ts => ts ? fmtDateTime(ts) : I18N.t("common.never", "从未");
    const rows = [
      [I18N.t("section.vm_verdict", "结论"), d.verdict || "-"],
      [I18N.t("section.vm_url", "地址"), d.url || "-"],
      [I18N.t("section.vm_last_write_ok", "最近一次写入成功"), at(d.last_write_ok_at)],
      [I18N.t("section.vm_last_write_err", "最近一次写入失败"), d.last_write_err ? `${at(d.last_write_err_at)} · ${d.last_write_err}` : "-"],
      [I18N.t("section.vm_last_read_ok", "最近一次读取成功"), at(d.last_read_ok_at)],
      [I18N.t("section.vm_last_read_err", "最近一次读取失败"), d.last_read_err ? `${at(d.last_read_err_at)} · ${d.last_read_err}` : "-"],
      [I18N.t("section.vm_breakers", "断路器（写/读）"), `${d.write_breaker || "-"} / ${d.read_breaker || "-"}`],
      [I18N.t("section.vm_probe", "现场探测 count(aiops_cpu_percent)"), d.probe_ok === false ? I18N.t("section.vm_probe_failed", "查询失败") : String(d.probe_series_count ?? "-")],
      [I18N.t("section.vm_oldest", "时序库里最早的数据"), d.oldest_data_label || "-"],
    ];
    box.innerHTML = `<div style="font-weight:600;margin-bottom:6px"><svg class=ico aria-hidden=true><use href=#i-alert></use></svg> ${esc(String(d.verdict || ""))}</div>` +
      rows.slice(1).map(([k, v]) => `<div><span style="opacity:.75">${esc(k)}：</span>${esc(String(v))}</div>`).join("");
  } catch (e) {
    anchorEl.textContent = I18N.t("section.history_diag", "查看时序库健康");
    toast(I18N.t("sre.load_failed", "加载失败") + ": " + e, "err");
  }
}
document.addEventListener("click", e => {
  const a = e.target && e.target.closest ? e.target.closest("[data-history-diag]") : null;
  if (!a) return;
  e.preventDefault();
  openHistoryDiagnostics(a);
});
function chartSpanLabel(h) {
  return h < 24 ? h + I18N.t("time.hour") : (h / 24) + I18N.t("time.day");
}
function renderChartControls(currentRange, prefix) {
  return CHART_SPANS.map(h =>
    `<button type="button" class="chip-btn ${currentRange === h ? "active" : ""}" data-${prefix}="${h}">${chartSpanLabel(h)}</button>`
  ).join("");
}

/**
 * 详情弹窗那台主机的在线态。主机列表还没到手时（从告警/Hyper-V 直接跳进来就可能）
 * 返回 null —— 此时按"未知"处理，宁可把按钮显出来，也不要因为缓存没热而凭空少掉入口。
 */
function detailHostOnline() {
  if (!DETAIL_HOST_ID) return null;
  const list = (typeof LAST_HOSTS !== "undefined" && Array.isArray(LAST_HOSTS) && LAST_HOSTS.length)
    ? LAST_HOSTS
    : (Array.isArray(window._cachedHosts) ? window._cachedHosts : []);
  const h = list.find(x => x && (x.id === DETAIL_HOST_ID || x.host_id === DETAIL_HOST_ID));
  return h ? !!h.online : null;
}

/**
 * 趋势弹窗右上角的远程动作：终端 / 桌面。
 *
 * 从概览点开一台机器看趋势，接下来十有八九就是要上去看一眼——没有这两个入口，用户得先关
 * 掉弹窗、切到主机页、再在列表里把这台机器找出来。图标与主机卡片上的那两个按钮完全一致，
 * 可见性规则也照抄（服务端开关 + 主机在线）：一个点了只会等 35 秒然后超时的按钮比没有更糟。
 *
 * 不关趋势弹窗：终端/桌面的遮罩在 DOM 里排在详情之后，天然盖在上面，Esc 也是一层层退
 * （见 nav.js 的 Escape 处理），关掉终端就回到刚才那张图。
 */
function renderDetailRemoteActions() {
  if (!DETAIL_HOST_ID || detailHostOnline() === false) return "";
  const btn = (act, key, fallback, svg) =>
    `<button type="button" class="chip-btn chip-icon-btn" data-detail-${act}
      title="${esc(I18N.t(key, fallback))}" aria-label="${esc(I18N.t(key, fallback))}">${svg}</button>`;
  const stroke = `viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"`;
  let html = "";
  if (typeof TERMINAL_ENABLED === "undefined" || TERMINAL_ENABLED) {
    html += btn("term", "ui.remote_terminal", "远程终端",
      `<svg ${stroke}><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg>`);
  }
  if (typeof DESKTOP_ENABLED === "undefined" || DESKTOP_ENABLED) {
    html += btn("desktop", "desktop.btn_title", "远程桌面（浏览器内推流）",
      `<svg ${stroke}><rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg>`);
  }
  return html ? `<span class="chart-actions">${html}</span>` : "";
}

function renderDetailToolbar(from, to) {
  const f = (typeof toLocalDatetimeValue === "function") ? toLocalDatetimeValue(from) : "";
  const t = (typeof toLocalDatetimeValue === "function") ? toLocalDatetimeValue(to) : "";
  return `<div class="chart-controls" id="detailChartControls">
        ${renderChartControls(DETAIL_CUSTOM ? -1 : DETAIL_TIME_RANGE, "range")}
        <button type="button" class="chip-btn ${DETAIL_CUSTOM ? "active" : ""}" data-custom-toggle title="${I18N.t("time.custom_range", "自定义时间范围")}">${I18N.t("time.custom", "自定义")}</button>
        ${typeof forecastChipHTML === "function" ? forecastChipHTML("host-detail") : ""}
        <button type="button" class="chip-btn ai-assist-btn" id="detailAIBtn" title="${I18N.t("hosts.ai_analyze_title","用 AI 解读该主机近期指标趋势")}"><span class="ai-assist-btn-ic"><svg class=ico aria-hidden=true><use href=#i-bot></use></svg></span>${I18N.t("hosts.ai_analyze","AI 分析")}</button>
        <span class="chart-custom-range" id="detailCustomPanel"${DETAIL_CUSTOM ? "" : " hidden"}>
          <input type="datetime-local" id="detailCustomFrom" class="dt-input" value="${f}">
          <span class="dt-sep">→</span>
          <input type="datetime-local" id="detailCustomTo" class="dt-input" value="${t}">
          <button type="button" class="chip-btn primary" data-custom-apply>${I18N.t("time.custom_apply", "应用")}</button>
        </span>
        ${renderDetailRemoteActions()}
      </div>`;
}

async function openDetail(id, name) {
  DETAIL_HOST_ID = id;
  DETAIL_HOST_NAME = name || id;
  DETAIL_TIME_RANGE = 1;
  DETAIL_CUSTOM = null;
  DETAIL_ANCHOR = null;
  DETAIL_SHARED_FC = null;
  // 每次打开主机趋势默认关闭预测（需手动点「预测」开启）
  if (typeof setChartForecastOn === "function") setChartForecastOn("host-detail", false);
  $("detailTitle").textContent = name + " " + I18N.t("section.recent_trend");
  const body = $("detailBody");
  const win = resolveDetailWindow();
  body.innerHTML = `${renderDetailToolbar(win.from, win.to)}<div class="empty-line">${I18N.t("ui.loading")}</div>`;
  $("detailMask").classList.add("show");
  await loadAndRenderCharts();
}

/** Align unix seconds down to step for stable PromQL buckets. */
function alignUnixFloor(ts, step) {
  step = Math.max(1, step | 0);
  return Math.floor(ts / step) * step;
}

/**
 * Client-side LOCF for core gauges when a sample is missing the field entirely
 * (undefined/null). Does NOT treat numeric 0 as missing — that needs server
 * presence maps (history_align.go). Prevents load1/5/15 from vanishing on
 * partial JSON / older API payloads.
 */
function alignHistoryGaugeSamples(samples) {
  // 每加一条曲线就要在这里加一个键：缺席的键不会被 LOCF 补齐，于是那条线会在任何一个
  // 字段缺失的采样点上断开——图上看起来像"指标没了"，实际只是这一帧的 JSON 少了个字段。
  const keys = [
    "cpu_percent", "cpu_cores", "mem_percent", "disk_percent", "swap_percent",
    "mem_used", "mem_total", "swap_used", "swap_total", "disk_used", "disk_total",
    "load1", "load5", "load15", "proc_count", "net_conns",
    "net_recv_rate", "net_sent_rate",
    "disk_io_util_percent", "disk_read_rate", "disk_write_rate",
    "disk_read_iops", "disk_write_iops",
    "uptime",
    "api_avail_percent", "api_avg_resp_ms", "api_p95_resp_ms", "api_throughput_rps",
    "task_fail_count", "task_timeout_sec"
  ];
  const last = Object.create(null);
  const out = [];
  for (const sm of samples || []) {
    if (!sm) continue;
    const row = Object.assign({}, sm);
    let ts = +row.timestamp;
    if (!Number.isFinite(ts) || ts <= 0) continue;
    if (ts > 1e12) ts = Math.floor(ts / 1000); // VM ms → unix sec
    row.timestamp = ts;
    for (const k of keys) {
      const v = row[k];
      if (v == null || (typeof v === "number" && !isFinite(v))) {
        if (last[k] != null) row[k] = last[k];
      } else {
        last[k] = +v;
      }
    }
    out.push(row);
  }
  out.sort((a, b) => a.timestamp - b.timestamp);
  return out;
}

/** Keep durable mounts (latest snapshot), not the union of every docker overlay
 *  that existed anywhere in the window — that union is what made 6h+ disk charts
 *  look like a rainbow scribble. */
function stableDiskPaths(samples, cap) {
  cap = cap || 12;
  const list = samples || [];
  if (!list.length) return [];
  const latest = list[list.length - 1];
  const fromLatest = (latest.disks || []).filter(d => d && d.path);
  if (fromLatest.length) {
    if (fromLatest.length <= cap) return fromLatest.map(d => d.path).sort();
    return fromLatest
      .slice()
      .sort((a, b) => (b.total || 0) - (a.total || 0))
      .slice(0, cap)
      .map(d => d.path)
      .sort();
  }
  const counts = Object.create(null);
  list.forEach(s => (s.disks || []).forEach(d => {
    if (d && d.path) counts[d.path] = (counts[d.path] || 0) + 1;
  }));
  const min = Math.max(3, Math.floor(list.length * 0.25));
  return Object.keys(counts)
    .filter(p => counts[p] >= min)
    .sort((a, b) => counts[b] - counts[a])
    .slice(0, cap)
    .sort();
}

function chartStepForSpan(spanSec) {
  let step = Math.floor(Math.max(1, spanSec) / 480);
  if (step < 5) step = 5;
  if (step > 3600) step = 3600;
  return step;
}

function formatChartXLabel(d, spanSec, t0, t1) {
  const pad = n => String(n).padStart(2, "0");
  const hhmm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  if (spanSec > 172800) return `${d.getMonth() + 1}/${d.getDate()}`;
  const crossesDay = Math.floor(t0 / 86400) !== Math.floor(t1 / 86400);
  if (spanSec > 6 * 3600 || crossesDay) {
    return `${d.getMonth() + 1}/${d.getDate()} ${hhmm}`;
  }
  return hhmm;
}

function fmtHistoryCoverage(sec) {
  sec = Math.max(0, Math.round(Number(sec) || 0));
  if (sec < 120) return sec + "秒";
  if (sec < 7200) return Math.round(sec / 60) + "分钟";
  if (sec < 172800) return (sec / 3600).toFixed(1).replace(/\.0$/, "") + "小时";
  return (sec / 86400).toFixed(1).replace(/\.0$/, "") + "天";
}

function downsampleChartSamples(samples, maxPts) {
  const n = (samples || []).length;
  if (!n || n <= maxPts) return samples;
  const out = new Array(maxPts);
  const step = (n - 1) / (maxPts - 1);
  for (let i = 0; i < maxPts; i++) {
    let idx = Math.round(i * step);
    if (idx >= n) idx = n - 1;
    out[i] = samples[idx];
  }
  return out;
}

/** Resolve [from,to] for host detail; freeze within the same host+preset session. */
function resolveDetailWindow() {
  if (DETAIL_CUSTOM) {
    DETAIL_ANCHOR = null;
    return { from: DETAIL_CUSTOM.from, to: DETAIL_CUSTOM.to };
  }
  const rangeH = DETAIL_TIME_RANGE;
  const spanSec = Math.max(3600, rangeH * 3600);
  const step = chartStepForSpan(spanSec);
  if (
    DETAIL_ANCHOR &&
    DETAIL_ANCHOR.hostId === DETAIL_HOST_ID &&
    DETAIL_ANCHOR.rangeH === rangeH &&
    DETAIL_ANCHOR.from < DETAIL_ANCHOR.to
  ) {
    return { from: DETAIL_ANCHOR.from, to: DETAIL_ANCHOR.to };
  }
  const now = Math.floor(Date.now() / 1000);
  const to = alignUnixFloor(now, step);
  const from = to - spanSec;
  DETAIL_ANCHOR = { hostId: DETAIL_HOST_ID, rangeH, from, to };
  return { from, to };
}

// 窗口概览：把当前值、均值、P95、峰值和告警线摆在一起。
//
// 二十多张曲线回答的是"怎么变的"，但排障的第一个问题往往是"现在到底什么水平、离触发
// 还有多远、这段时间最坏到过哪里"。这三个数从曲线上只能靠眼睛估，而它们恰恰是写进
// 工单和复盘里的那几个数字。P95 而不是均值做主判据：均值会把一段 5 分钟的打满摊平到
// 看不见，而那 5 分钟正是用户感知到的全部。
function trendStat(samples, get) {
  let cur = null, sum = 0, n = 0, max = -Infinity;
  const vals = [];
  for (const sm of samples || []) {
    const v = get(sm);
    if (v == null || !isFinite(v)) continue;
    cur = v; sum += v; n++;
    if (v > max) max = v;
    vals.push(v);
  }
  if (!n) return null;
  // 近期变化：窗口最后 1/4 的均值 − 最前 1/4 的均值。"现在比刚才高了多少"是看趋势时
  // 第一眼要的数，曲线上只能靠目测两端；点太少（<8）时不给，免得一个毛刺就显示成趋势。
  let delta = null;
  if (vals.length >= 8) {
    const q = Math.max(1, Math.floor(vals.length / 4));
    const mean = a => a.reduce((x, y) => x + y, 0) / a.length;
    delta = mean(vals.slice(-q)) - mean(vals.slice(0, q));
  }
  const sorted = vals.slice().sort((a, b) => a - b);
  const p95 = sorted[Math.min(sorted.length - 1, Math.floor(sorted.length * 0.95))];
  return { cur, avg: sum / n, p95, max, delta };
}

// ---------------------------------------------------------------------------
// GPU 趋势辅助：身份、按卡取值、跨卡聚合、进程表
// ---------------------------------------------------------------------------

/** 与 shared.GPUInfo.Key() 一致：uuid > index > name。 */
function gpuKeyOf(g) {
  if (!g) return "";
  if (g.uuid) return "u:" + g.uuid;
  if (g.index != null && g.index !== "") return "i:" + g.index;
  return "n:" + (g.name || "GPU");
}

/** "GPU3 · NVIDIA A100"；老 agent 不报序号时就是型号名。 */
function gpuLabelOf(g) {
  const name = (g && g.name) || "GPU";
  return (g && g.index != null && g.index !== "") ? `GPU${g.index} · ${name}` : name;
}

const _gpuSampleIndex = new WeakMap();
function gpuMapOf(s) {
  let m = _gpuSampleIndex.get(s);
  if (!m) {
    m = new Map();
    for (const g of (s && s.gpus) || []) if (g) m.set(gpuKeyOf(g), g);
    if (s && typeof s === "object") _gpuSampleIndex.set(s, m);
  }
  return m;
}

/** 窗口里出现过的 GPU（最新样本优先，否则取并集），按序号排序。 */
function gpuInventory(samples) {
  const meta = new Map();
  const add = g => { const k = gpuKeyOf(g); if (k && !meta.has(k)) meta.set(k, g); };
  ((samples[samples.length - 1] || {}).gpus || []).forEach(add);
  if (!meta.size) samples.forEach(s => (s.gpus || []).forEach(add));
  // 最新一份完整读数（取限值/容量这类水平量）
  const latestOf = k => {
    for (let i = samples.length - 1; i >= 0; i--) { const g = gpuMapOf(samples[i]).get(k); if (g) return g; }
    return meta.get(k) || {};
  };
  const idxNum = g => { const n = parseInt(g.index, 10); return isFinite(n) ? n : 1e9; };
  return [...meta.entries()]
    .map(([key, g]) => ({ key, sk: key.replace(/[^\w-]/g, "_"), label: gpuLabelOf(g), latest: latestOf(key) }))
    .sort((a, b) => idxNum(a.latest) - idxNum(b.latest) || a.label.localeCompare(b.label) || a.key.localeCompare(b.key));
}

/** 某块卡某字段的取值函数。opts.zeroIfMissing：老字段 omitempty，缺席即 0；opts.scale：单位换算。 */
function gpuFieldOf(key, field, opts) {
  const scale = (opts && opts.scale) || 1;
  const zero = !!(opts && opts.zeroIfMissing);
  return s => {
    const g = gpuMapOf(s).get(key);
    if (!g) return null;
    const v = g[field];
    if (v == null || !isFinite(+v)) return zero ? 0 : null;
    return (+v) * scale;
  };
}

function gpuAnyField(samples, field, positiveOnly) {
  return (samples || []).some(s => ((s && s.gpus) || []).some(g => {
    if (!g || g[field] == null || !isFinite(+g[field])) return false;
    return !positiveOnly || +g[field] > 0;
  }));
}

/** 跨卡聚合：mode = avg | max | min | sum。 */
function gpuAggOf(field, mode, zeroIfMissing, scale) {
  const k = scale || 1;
  return s => {
    const vals = [];
    for (const g of (s && s.gpus) || []) {
      if (!g) continue;
      const v = g[field];
      if (v == null || !isFinite(+v)) { if (zeroIfMissing) vals.push(0); continue; }
      vals.push(+v);
    }
    if (!vals.length) return null;
    let r;
    if (mode === "max") r = Math.max(...vals);
    else if (mode === "min") r = Math.min(...vals);
    else if (mode === "sum") r = vals.reduce((a, b) => a + b, 0);
    else r = vals.reduce((a, b) => a + b, 0) / vals.length;
    return r * k;
  };
}

/** 窗口峰值：新 agent 报 util_max；老 agent 没有，就用 util_percent 本身。 */
function gpuPeakUtil(s) {
  const gs = (s && s.gpus) || [];
  if (!gs.length) return null;
  return Math.max(...gs.map(g => Math.max(+g.util_max || 0, +g.util_percent || 0)));
}

/** 趋势弹窗那台主机的最新样本（带 GPU 进程表；历史样本不存进程）。 */
function detailHostLatest() {
  if (!DETAIL_HOST_ID) return null;
  const list = (typeof LAST_HOSTS !== "undefined" && Array.isArray(LAST_HOSTS) && LAST_HOSTS.length)
    ? LAST_HOSTS
    : (Array.isArray(window._cachedHosts) ? window._cachedHosts : []);
  const h = list.find(x => x && (x.id === DETAIL_HOST_ID || x.host_id === DETAIL_HOST_ID));
  return (h && h.latest) || null;
}

/** 当前 GPU 状态表：每卡功耗/上限、频率、降频原因 + 占用显存最多的进程。 */
function renderGPUStatusTable(latest) {
  const gpus = ((latest && latest.gpus) || []).slice()
    .sort((a, b) => (parseInt(a.index, 10) || 0) - (parseInt(b.index, 10) || 0));
  if (!gpus.length) return "";
  const gb = v => (v / 1073741824).toFixed(v >= 100 * 1073741824 ? 0 : 1) + I18N.t("unit.gb", "G");
  const thrName = r => I18N.t("section.gpu_thr_" + r, r);
  const rows = gpus.map(g => {
    const power = (+g.power_w > 0) ? `${(+g.power_w).toFixed(0)}${+g.power_limit_w > 0 ? " / " + (+g.power_limit_w).toFixed(0) : ""} W` : "—";
    const clk = (+g.sm_clock_mhz > 0) ? `${(+g.sm_clock_mhz).toFixed(0)}${+g.sm_clock_max_mhz > 0 ? " / " + (+g.sm_clock_max_mhz).toFixed(0) : ""} MHz` : "—";
    const thr = (g.throttle_reasons || []).length ? g.throttle_reasons.map(thrName).join("、") : "—";
    const procs = (g.processes || []).map(p => `${esc(p.name || "?")}<span class="muted">#${+p.pid || 0}</span> ${gb(+p.mem_used || 0)}`).join("<br>");
    const procCell = procs || (g.proc_count != null ? (g.proc_count === 0 ? I18N.t("section.gpu_no_procs", "无计算进程") : String(g.proc_count)) : "—");
    return `<tr><td>${esc(gpuLabelOf(g))}</td><td class="mono">${(+g.util_percent || 0).toFixed(0)}% / ${(Math.max(+g.util_max || 0, +g.util_percent || 0)).toFixed(0)}%</td>` +
      `<td class="mono">${gb(+g.mem_used || 0)} / ${gb(+g.mem_total || 0)}</td><td class="mono">${(+g.temp > 0) ? (+g.temp).toFixed(0) + "℃" : "—"}</td>` +
      `<td class="mono">${power}</td><td class="mono">${clk}</td><td>${esc(thr)}</td><td>${procCell}</td></tr>`;
  }).join("");
  return `<div class="gpu-status"><div class="chart-group-sub">${I18N.t("section.gpu_status_now", "当前 GPU 状态与进程占用")}</div>
    <div class="table-wrap"><table class="gpu-status-tbl"><thead><tr>
      <th>GPU</th><th>${I18N.t("section.gpu_util_avg_peak", "利用率 均值/峰值")}</th><th>${I18N.t("section.gpu_vram_short", "显存")}</th>
      <th>${I18N.t("section.gpu_temp_short", "温度")}</th><th>${I18N.t("section.gpu_power_short", "功耗/上限")}</th>
      <th>${I18N.t("section.gpu_clock_short", "SM 频率/最高")}</th><th>${I18N.t("section.gpu_throttle_short", "降频原因")}</th>
      <th>${I18N.t("section.gpu_procs_top", "进程（按显存）")}</th></tr></thead><tbody>${rows}</tbody></table></div></div>`;
}

/** 阈值状态取自**峰值**：窗口里越过过告警线，就算此刻回落了也必须显示出来——
 *  "刚才炸过一次"和"一直很稳"是两件完全不同的事。 */
function trendStatClass(st, warn, crit) {
  if (!st) return "";
  const c = +crit, w = +warn;
  if (isFinite(c) && c > 0 && st.max >= c) return " is-crit";
  if (isFinite(w) && w > 0 && st.max >= w) return " is-warn";
  return "";
}

function renderTrendStats(items) {
  // 没有数据的项（trendStat 返回 null）直接跳过：以前全靠调用方用 hasXxx 守卫，漏一处
  // 就是 st.cur 的 TypeError，整个趋势弹窗白屏。
  const cells = items.filter(it => it && it.st).map(it => {
    const st = it.st;
    const lim = [];
    if (+it.warn > 0) lim.push(`${I18N.t("chart.warn_line", "告警线")} ${it.fmt(+it.warn)}`);
    if (+it.crit > 0) lim.push(`${I18N.t("chart.crit_line", "严重线")} ${it.fmt(+it.crit)}`);
    // it.delta：显示"近期变化"（最后 1/4 窗口 vs 最前 1/4）。变化小于峰值的 2% 视为持平。
    let deltaHTML = "";
    if (it.delta && st.delta != null) {
      const d = st.delta, eps = Math.max(Math.abs(st.max) * 0.02, 1e-9);
      const arrow = d > eps ? "↑" : d < -eps ? "↓" : "→";
      const cls = d > eps ? " up" : d < -eps ? " down" : "";
      deltaHTML = `<div class="tstat-delta${cls}">${I18N.t("section.stat_recent_change", "近期变化")} ${arrow} ${esc(it.fmt(Math.abs(d)))}</div>`;
    }
    return `<div class="tstat${trendStatClass(st, it.warn, it.crit)}">
      <div class="tstat-k">${esc(it.label)}</div>
      <div class="tstat-v">${esc(it.fmt(st.cur))}</div>
      <div class="tstat-sub">${I18N.t("section.stat_avg", "均值")} ${esc(it.fmt(st.avg))} · P95 ${esc(it.fmt(st.p95))} · ${I18N.t("section.stat_max", "峰值")} ${esc(it.fmt(st.max))}</div>
      ${deltaHTML}
      ${lim.length ? `<div class="tstat-lim">${esc(lim.join(" · "))}</div>` : ""}
    </div>`;
  });
  if (!cells.length) return "";
  return `<div class="trend-stats">${cells.join("")}</div>`;
}

async function loadAndRenderCharts() {
  const body = $("detailBody");
  const win = resolveDetailWindow();
  const from = win.from;
  const to = win.to;
  const spanH = Math.max(0, (to - from) / 3600); // effective window in hours
  const load = (typeof beginRangeLoad === "function")
    ? beginRangeLoad("host-detail:" + DETAIL_HOST_ID)
    : { signal: undefined, isCurrent: () => true, seq: 0 };
  DETAIL_LOAD_SEQ = load.seq;
  DETAIL_SHARED_FC = null;

  // 取消上一轮懒加载观察，避免切时间范围后旧回调继续触发。
  if (DETAIL_CHART_IO) { try { DETAIL_CHART_IO.disconnect(); } catch (_) {} DETAIL_CHART_IO = null; }
  DETAIL_CHART_PENDING = {};
  // Drop previous canvas chart state so stale paint cannot reuse registry.
  Object.keys(DETAIL_CHARTS || {}).forEach(k => {
    try {
      const c = DETAIL_CHARTS[k] && DETAIL_CHARTS[k].canvas;
      if (c) c._chart = null;
    } catch (_) {}
  });
  DETAIL_CHARTS = {};

  try {
    const r = await fetch(`${API}/hosts/${encodeURIComponent(DETAIL_HOST_ID)}/history?from=${from}&to=${to}`,
      load.signal ? { signal: load.signal } : undefined);
    if (!load.isCurrent()) return;
    if (!r.ok) throw new Error("HTTP " + r.status);
    const rawSamples = await r.json().catch(() => []);
    if (!load.isCurrent()) return;
    const samples = alignHistoryGaugeSamples(Array.isArray(rawSamples) ? rawSamples : []);
    // best-effort，不阻塞出图：只有第一次真的发请求，之后走缓存。
    try { await loadDetailThresholds(load.signal); } catch (_) {}
    if (!load.isCurrent()) return;
    if (!samples.length) {
      DETAIL_SAMPLES = [];
      const src = (r.headers && r.headers.get) ? (r.headers.get("X-AIOps-History-Source") || "") : "";
      const emptyHint = historySourceHintText(src);
      const emptyExtra = emptyHint ? `<div class="hint">${emptyHint}</div>` : "";
      body.innerHTML = `${renderDetailToolbar(from, to)}<div class="empty-line">${I18N.t("empty.no_history")}</div>${emptyExtra}`;
      return;
    }
    DETAIL_SAMPLES = samples;

    // 组织图表：每个图表包裹在 .chart-wrap 内，右上角提供放大按钮；真正绘制延后到可见时（懒加载）。
    //
    // 编排原则（这一版重写的依据）：
    //   1. 采到的指标要全部画出来。swap / 磁盘 IO 饱和度 / 运行时长 / 内存与磁盘的绝对
    //      用量 / 接口与任务指标，采集端一直在报、时序库一直在存（见 vm.go 的 push），
    //      但页面上一条都没有——排障时只能去查 PromQL，等于把面板的价值让了出去。
    //   2. 能同图对比的就不要拆图。SRE 看趋势看的是**关系**：内存涨的同时 swap 有没有
    //      跟着涨（真内存压力 vs 缓存）、负载升高时 CPU 是不是也升高（跑满 vs 阻塞在
    //      IO）、进程数和连接数是不是同步冲高（连接泄漏 vs 业务量）。分成两张图各看各的，
    //      这些关系就得靠人脑对齐时间轴。
    //   3. 每条曲线都要能接回告警。阈值（cpu_warn/mem_crit/load_warn×核数/…）以虚线画在
    //      同一张图上，"现在离触发还有多远"变成一眼可见，而不是记在另一个页面里。
    //      这是"数据支撑 → 闭环"的最后一公里。
    DETAIL_CHART_PENDING = {};
    const gran = spanH <= 2 ? I18N.t("time.raw") : spanH <= 48 ? I18N.t("time.1m_agg") : I18N.t("time.5m_agg");
    const dataSpan = samples.length > 1 ? (samples[samples.length - 1].timestamp - samples[0].timestamp) : 0;
    const reqSpan = Math.max(0, to - from);
    const src = (r.headers && r.headers.get) ? (r.headers.get("X-AIOps-History-Source") || "") : "";
    const srcReason = (r.headers && r.headers.get) ? (r.headers.get("X-AIOps-History-Reason") || "") : "";
    const srcText = historySourceHintText(src);
    const srcHint = srcText ? ` · ${srcText}` : "";
    const coverHint = (reqSpan > 3600 && dataSpan > 0 && dataSpan < reqSpan * 0.5)
      ? ` · ${I18N.t("section.partial_history", "仅覆盖")} ${fmtHistoryCoverage(dataSpan)} / ${fmtHistoryCoverage(reqSpan)}`
      : "";
    const hasGPU = samples.some(s => Array.isArray(s.gpus) && s.gpus.length);
    const hasConns = samples.some(s => Array.isArray(s.conns) && s.conns.length);
    const anyPositive = (key) => samples.some(s => +s[key] > 0);
    const hasAPI = ["api_avail_percent", "api_avg_resp_ms", "api_p95_resp_ms", "api_throughput_rps"].some(anyPositive);
    const hasTask = ["task_fail_count", "task_timeout_sec"].some(anyPositive);
    const hasSwap = samples.some(s => +s.swap_total > 0 || +s.swap_percent > 0);
    const hasIOUtil = anyPositive("disk_io_util_percent");
    const hasUptime = anyPositive("uptime");
    const cores = (() => {
      for (let i = samples.length - 1; i >= 0; i--) { const c = +samples[i].cpu_cores; if (c > 0) return c; }
      return 0;
    })();

    const pct = v => v.toFixed(1) + '%';
    const gbUnit = I18N.t("unit.gb", "G");
    const gib = v => v / 1073741824;
    const fmtGB = v => (v >= 100 ? v.toFixed(0) : v.toFixed(1)) + gbUnit;
    const fmtMs = v => (v >= 1000 ? (v / 1000).toFixed(2) + 's' : v.toFixed(0) + 'ms');
    const fmtCount = v => v.toFixed(0);
    const fmtHours = v => (v >= 48 ? (v / 24).toFixed(1) + I18N.t("time.day", "天") : v.toFixed(1) + I18N.t("time.hour", "小时"));

    // 阈值虚线：值 ≤0 视为未配置，直接不画（画一条 0 的线只会误导）。
    const TH = DETAIL_THRESHOLDS || {};
    const thLine = (key, label, value, crit, fmt) => {
      const v = +value;
      if (!isFinite(v) || v <= 0) return null;
      const tag = crit ? I18N.t("chart.crit_line", "严重线") : I18N.t("chart.warn_line", "告警线");
      return {
        key, label: `${label} · ${tag}`, color: crit ? '#f2545b' : '#f7b23b',
        // kind:'threshold' 让放大预览留住这条线：那里会把 dashed 一律当成预测线剔掉，
        // 而恰恰是放大看细节的时候最需要知道"离触发还有多远"。
        dashed: true, kind: 'threshold', fmt: fmt || (x => x.toFixed(0)), transform: () => v
      };
    };
    // 自动缩放的图上，一条远高于真实数据的阈值线会把真实曲线压成贴底的直线：IOPS 实际
    // 200、告警线 5000，画上去之后 Y 轴顶到 10000，两条真曲线彻底看不出形状。所以只有
    // 阈值离实测范围不远（≤1.6×）时才画线；被略过的阈值仍然写在上方的窗口概览里，信息
    // 不丢。固定 0–100 的百分比图没有这个问题，直接画。
    const withTh = (series, lines, fixedScale) => {
      const keep = (lines || []).filter(Boolean);
      if (!keep.length) return series;
      if (fixedScale) return series.concat(keep);
      let obs = -Infinity;
      for (const s of series) {
        for (const sm of samples) {
          const v = s.transform ? s.transform(sm) : sm[s.key];
          if (v != null && isFinite(+v) && +v > obs) obs = +v;
        }
      }
      if (!isFinite(obs) || obs <= 0) return series;
      return series.concat(keep.filter(l => {
        const v = l.transform ? +l.transform(samples[0]) : NaN;
        return isFinite(v) && v <= obs * 1.6;
      }));
    };

    // 分组：一屏二十多张图，没有分组就只能靠滚动碰运气。
    const groups = [];
    const group = (title) => { const g = { title, ids: [] }; groups.push(g); return g; };
    const put = (g, id, series, yMin, yMax, title) => {
      if (!g || !series || !series.length) return;
      DETAIL_CHART_PENDING[id] = { samples, series, yMin, yMax, title, axisFrom: from, axisTo: to };
      g.ids.push(id);
    };

    // ---------- 总览 ----------
    const gOverview = group(I18N.t("group.overview", "总览"));
    put(gOverview, 'chartCombo', [
      { key: 'cpu_percent', label: I18N.t("section.cpu_usage"), color: '#4c8dff', fmt: pct },
      { key: 'mem_percent', label: I18N.t("section.mem_usage"), color: '#8b5cf6', fmt: pct },
      ...(hasSwap ? [{ key: 'swap_percent', label: I18N.t("section.swap_usage", "交换分区使用率"), color: '#e06c9a', fmt: pct }] : []),
      { key: 'disk_percent', label: I18N.t("section.disk_usage") + " · " + I18N.t("section.disk_agg", "聚合"), color: '#f7b23b', fmt: pct },
      ...(hasIOUtil ? [{ key: 'disk_io_util_percent', label: I18N.t("section.disk_io_util", "磁盘 IO 饱和度"), color: '#2fd07a', fmt: pct }] : []),
    ], 0, 100, I18N.t("section.saturation_overview", "饱和度总览 · CPU / 内存 / 交换 / 磁盘 / IO"));

    // ---------- CPU 与负载 ----------
    const gCPU = group(I18N.t("group.cpu", "CPU 与负载"));
    put(gCPU, 'chartCPU', withTh(
      [{ key: 'cpu_percent', label: I18N.t("section.cpu_usage"), color: '#4c8dff', fmt: pct }],
      [thLine('th_cpu_w', I18N.t("section.cpu_usage"), TH.cpu_warn, false, pct),
       thLine('th_cpu_c', I18N.t("section.cpu_usage"), TH.cpu_crit, true, pct)], true
    ), 0, 100, I18N.t("section.cpu_usage"));
    // 负载与「核数」画在一起：load1 越过核数线 = 运行队列开始排队，这是负载唯一有意义的
    // 读法；只看绝对值，4 核机器的 8 和 64 核机器的 8 在图上一模一样。
    put(gCPU, 'chartLoad', withTh([
      { key: 'load1', label: I18N.t("section.load_1m_label"), color: '#4c8dff', fmt: v => v.toFixed(2) },
      { key: 'load5', label: I18N.t("section.load_5m_label"), color: '#f7b23b', fmt: v => v.toFixed(2) },
      { key: 'load15', label: I18N.t("section.load_15m_label"), color: '#f2545b', fmt: v => v.toFixed(2) },
    ], [
      // 告警线本身就是「核数 × 倍率」，配了阈值就不再画裸核数线——三条虚线会把三条真曲线
      // 淹掉，而 tooltip 里每一次悬停都要多读三行常量。没配阈值时核数线是唯一的饱和参照。
      (cores > 0 && !(+TH.load_warn > 0 || +TH.load_crit > 0))
        ? { key: 'th_cores', label: I18N.t("section.cpu_cores_line", "CPU 核数（饱和线）") + ` · ${cores}`, color: '#8a95a8', dashed: true, kind: 'threshold', fmt: v => v.toFixed(0), transform: () => cores }
        : null,
      cores > 0 ? thLine('th_load_w', I18N.t("section.load_avg_short", "负载"), cores * (+TH.load_warn || 0), false, v => v.toFixed(1)) : null,
      cores > 0 ? thLine('th_load_c', I18N.t("section.load_avg_short", "负载"), cores * (+TH.load_crit || 0), true, v => v.toFixed(1)) : null
    ], false), 0, null, I18N.t("section.load_avg"));

    // ---------- 内存 ----------
    const gMem = group(I18N.t("group.memory", "内存"));
    put(gMem, 'chartMem', withTh([
      { key: 'mem_percent', label: I18N.t("section.mem_usage"), color: '#8b5cf6', fmt: pct },
      ...(hasSwap ? [{ key: 'swap_percent', label: I18N.t("section.swap_usage", "交换分区使用率"), color: '#e06c9a', fmt: pct }] : []),
    ], [
      thLine('th_mem_w', I18N.t("section.mem_usage"), TH.mem_warn, false, pct),
      thLine('th_mem_c', I18N.t("section.mem_usage"), TH.mem_crit, true, pct)
    ], true), 0, 100, hasSwap ? I18N.t("section.mem_and_swap", "内存与交换使用率") : I18N.t("section.mem_usage"));
    // 绝对用量：百分比回答「还剩多少余量」，字节数回答「够不够再放一个实例」。两个问题
    // 都要有人回答，而且 total 线让"总量变了"（扩容 / 缩容 / 被别的容器吃掉）无处可藏。
    put(gMem, 'chartMemBytes', [
      { key: 'mem_used_gb', label: I18N.t("section.mem_used_label", "内存已用"), color: '#8b5cf6', fmt: fmtGB, transform: s => s.mem_used != null ? gib(+s.mem_used) : null },
      { key: 'mem_total_gb', label: I18N.t("section.mem_total_label", "内存总量"), color: '#8a95a8', dashed: true, fmt: fmtGB, transform: s => s.mem_total != null ? gib(+s.mem_total) : null },
      ...(hasSwap ? [{ key: 'swap_used_gb', label: I18N.t("section.swap_used_label", "交换已用"), color: '#e06c9a', fmt: fmtGB, transform: s => s.swap_used != null ? gib(+s.swap_used) : null }] : []),
    ], 0, null, I18N.t("section.mem_bytes", "内存与交换用量"));

    // ---------- 磁盘 ----------
    const gDisk = group(I18N.t("group.disk", "磁盘"));
    const diskKeys = stableDiskPaths(samples, 12);
    const latestDisk = {};
    for (let i = samples.length - 1; i >= 0 && Object.keys(latestDisk).length < diskKeys.length; i--) {
      (samples[i].disks || []).forEach(d => { if (d && d.path && !(d.path in latestDisk)) latestDisk[d.path] = d; });
    }
    const diskColor = idx => SERIES_PALETTE[idx % SERIES_PALETTE.length];
    const diskLabel = (path) => {
      const d = latestDisk[path];
      const shortPath = shortenMountPath(path);
      if (!d || !d.total) return I18N.t("ui.disk_label", "磁盘") + ' ' + shortPath;
      const used = gib(d.used), tot = gib(d.total);
      return `${I18N.t("ui.disk_label", "磁盘")} ${shortPath} · ${I18N.t("ui.used", "已用")} ${used.toFixed(0)}/${tot.toFixed(0)}${gbUnit} · ${I18N.t("ui.free", "剩")} ${(tot - used).toFixed(0)}${gbUnit}`;
    };
    const diskSeries = diskKeys.map((path, idx) => ({
      key: `disk_${path}`, label: diskLabel(path), color: diskColor(idx), fmt: pct,
      transform: (s) => { const d = (s.disks || []).find(x => x.path === path); return d ? d.percent : null; }
    }));
    put(gDisk, 'chartDisk', withTh(
      diskSeries.length
        ? diskSeries
        : [{ key: 'disk_percent', label: (I18N.t("section.root_partition", "根分区")) + " · " + I18N.t("section.disk_agg", "聚合"), color: '#f7b23b', fmt: pct }],
      [thLine('th_disk_w', I18N.t("section.disk_usage"), TH.disk_warn, false, pct),
       thLine('th_disk_c', I18N.t("section.disk_usage"), TH.disk_crit, true, pct)], true
    ), 0, 100, I18N.t("section.disk_usage"));
    // 剩余空间（GB）是容量规划唯一能直接用的量纲，配上工具栏的「预测」就是"还有几天写满"。
    // 百分比在 4TB 盘上从 80% 到 90% 是 400GB，在 40GB 盘上是 4GB——同一条曲线，两种紧迫度。
    const diskFreeSeries = diskKeys.map((path, idx) => ({
      key: `diskfree_${path}`, label: `${I18N.t("ui.disk_label", "磁盘")} ${shortenMountPath(path)}`, color: diskColor(idx), fmt: fmtGB,
      transform: (s) => {
        const d = (s.disks || []).find(x => x.path === path);
        if (!d || !d.total) return null;
        return gib(Math.max(0, (+d.total || 0) - (+d.used || 0)));
      }
    }));
    put(gDisk, 'chartDiskFree', diskFreeSeries.length ? diskFreeSeries : [
      { key: 'disk_free_gb', label: I18N.t("section.disk_free", "磁盘剩余空间"), color: '#2fd07a', fmt: fmtGB,
        transform: s => (s.disk_total != null && s.disk_used != null) ? gib(Math.max(0, (+s.disk_total) - (+s.disk_used))) : null },
    ], 0, null, I18N.t("section.disk_free", "磁盘剩余空间"));
    if (hasIOUtil) {
      put(gDisk, 'chartDiskUtil', withTh(
        [{ key: 'disk_io_util_percent', label: I18N.t("section.disk_io_util", "磁盘 IO 饱和度"), color: '#2fd07a', fmt: pct }],
        [thLine('th_io_w', I18N.t("section.disk_io_util", "磁盘 IO 饱和度"), TH.diskio_warn, false, pct),
         thLine('th_io_c', I18N.t("section.disk_io_util", "磁盘 IO 饱和度"), TH.diskio_crit, true, pct)], true
      ), 0, 100, I18N.t("section.disk_io_util", "磁盘 IO 饱和度"));
    }
    put(gDisk, 'chartDiskIO', [
      { key: 'disk_read_rate', label: I18N.t("ui.disk_read"), color: '#2fd07a', fmt: fmtIORate },
      { key: 'disk_write_rate', label: I18N.t("ui.disk_write"), color: '#f7b23b', fmt: fmtIORate },
    ], 0, null, I18N.t("ui.disk_io"));
    put(gDisk, 'chartIOPS', withTh([
      { key: 'disk_read_iops', label: I18N.t("ui.disk_read_iops"), color: '#2fd07a', fmt: fmtIOPS },
      { key: 'disk_write_iops', label: I18N.t("ui.disk_write_iops"), color: '#f7b23b', fmt: fmtIOPS },
    ], [
      thLine('th_iops_w', 'IOPS', TH.iops_warn, false, fmtIOPS),
      thLine('th_iops_c', 'IOPS', TH.iops_crit, true, fmtIOPS)
    ], false), 0, null, I18N.t("ui.disk_iops_title"));

    // ---------- 网络 ----------
    const gNet = group(I18N.t("group.network", "网络"));
    put(gNet, 'chartNet', [
      { key: 'net_recv_rate', label: I18N.t("section.net_recv"), color: '#2fd07a', fmt: fmtRate },
      { key: 'net_sent_rate', label: I18N.t("section.net_send"), color: '#43b6f0', fmt: fmtRate },
    ], 0, null, I18N.t("section.net_throughput"));
    if (hasConns) {
      const sumProto = (s, proto) => Array.isArray(s.conns) ? s.conns.reduce((a, c) => c.proto === proto ? a + (c.count || 0) : a, 0) : null;
      const sumAll = (s) => Array.isArray(s.conns) ? s.conns.reduce((a, c) => a + (c.count || 0), 0) : null;
      // 告警看的是 TCP+UDP 总数，所以总数必须是图上的一条线——否则阈值线和曲线不是一回事。
      put(gNet, 'chartConns', withTh([
        { key: 'conn_all', label: I18N.t("section.conn_total", "连接总数"), color: '#8b5cf6', fmt: fmtCount, transform: sumAll },
        { key: 'conn_tcp', label: 'TCP', color: '#43b6f0', fmt: fmtCount, transform: (s) => sumProto(s, 'tcp') },
        { key: 'conn_udp', label: 'UDP', color: '#2fd07a', fmt: fmtCount, transform: (s) => sumProto(s, 'udp') },
      ], [
        thLine('th_conn_w', I18N.t("section.conn_total", "连接总数"), TH.conn_warn, false, fmtCount),
        thLine('th_conn_c', I18N.t("section.conn_total", "连接总数"), TH.conn_crit, true, fmtCount)
      ], false), 0, null, I18N.t("section.conn_count"));
      const KEY_STATES = ['ESTABLISHED', 'TIME_WAIT', 'LISTEN', 'CLOSE_WAIT', 'SYN_SENT', 'FIN_WAIT1', 'FIN_WAIT2'];
      const stateSet = KEY_STATES.filter(st => samples.some(s => (s.conns || []).some(c => c.proto === 'tcp' && c.state === st)));
      const stateColors = { ESTABLISHED: '#4c8dff', TIME_WAIT: '#f7b23b', LISTEN: '#2fd07a', CLOSE_WAIT: '#f2545b', SYN_SENT: '#e06c9a', FIN_WAIT1: '#8b5cf6', FIN_WAIT2: '#43b6f0' };
      const stateSeries = stateSet.map((st, idx) => ({
        key: `cst_${idx}`, label: st, color: stateColors[st] || '#8b5cf6', fmt: fmtCount,
        transform: (s) => { if (!Array.isArray(s.conns)) return null; const c = s.conns.find(x => x.proto === 'tcp' && x.state === st); return c ? c.count : 0; }
      }));
      put(gNet, 'chartConnStates', stateSeries, 0, null, I18N.t("section.conn_states"));
    }

    // ---------- 系统 ----------
    const gSys = group(I18N.t("group.system", "系统"));
    // 进程数与连接数同图：一起冲高通常是业务量，只有连接冲高多半是连接泄漏或对端不收，
    // 只有进程冲高多半是 fork 失控。分开画就只剩两条各自无解释力的曲线。
    put(gSys, 'chartProc', [
      { key: 'proc_count', label: I18N.t("section.proc_count_label", "进程数"), color: '#8b5cf6', fmt: fmtCount },
      { key: 'net_conns', label: I18N.t("section.conn_established", "已建立连接"), color: '#43b6f0', fmt: fmtCount },
    ], 0, null, I18N.t("section.proc_and_conns", "进程数与连接数"));
    if (hasUptime) {
      // 运行时长掉回 0 = 主机重启过。这是最便宜也最常被漏掉的一条线索：故障时间点旁边
      // 的一次重启，能直接解释掉一整段"指标为什么全断了"。
      put(gSys, 'chartUptime', [
        { key: 'uptime_h', label: I18N.t("section.uptime_label", "已运行"), color: '#2fd07a', fmt: fmtHours, transform: s => s.uptime != null ? (+s.uptime) / 3600 : null },
      ], 0, null, I18N.t("section.uptime_trend", "运行时长（掉回 0 即为重启）"));
    }

    // ---------- GPU ----------
    // 身份按 uuid > index > name（与 shared.GPUInfo.Key() 一致）。以前按型号名 find()，8 块
    // 同型号卡全部匹配到第一块，图上永远只有一条线；现在每块卡一条，图例写成 "GPU3 · A100"。
    //
    // 编排：先看"忙不忙、均不均"（利用率 + 负载均衡），再看"为什么慢"（显存带宽、温度、
    // 功耗与上限、SM 频率、降频占比），最后看"谁在用"（进程数 + 当前进程表）。没有数据的
    // 维度（被动散热卡没有风扇、消费卡没有 ECC、AMD/macOS 没有进程）不画空图。
    if (hasGPU) {
      const gGPU = group(I18N.t("group.gpu", "GPU"));
      gGPU.isGPU = true; // 该组末尾附"当前 GPU 状态与进程占用"表
      const gpalette = SERIES_PALETTE;
      const gcolor = idx => gpalette[idx % gpalette.length];
      const gpuList = gpuInventory(samples);
      const multi = gpuList.length > 1;
      const fmtPct0 = v => v.toFixed(0) + '%';
      const fmtC = v => v.toFixed(0) + '℃';
      const fmtW = v => v.toFixed(0) + ' W';
      const fmtMHz = v => v.toFixed(0) + ' MHz';
      // zeroIfMissing：老字段（util/temp/mem_*）带 omitempty，值为 0 时 JSON 里干脆没有——
      // 对这些字段"缺席 = 0"；新字段缺席才是"不支持"，返回 null 让曲线断开而不是贴 0。
      const perGPU = (prefix, field, fmt, opts) => gpuList.map((g, idx) => ({
        key: `${prefix}_${g.sk}`, label: g.label, color: gcolor(idx), fmt,
        transform: gpuFieldOf(g.key, field, opts || {}),
      }));
      const refLine = (key, label, value, fmt) => (isFinite(+value) && +value > 0) ? {
        key, label, color: '#94a3b8', dashed: true, kind: 'threshold', fmt, transform: () => +value,
      } : null;

      put(gGPU, 'chartGPU', withTh(perGPU('gpu', 'util_percent', fmtPct0, { zeroIfMissing: true }),
        [thLine('th_gpu_w', 'GPU', TH.gpu_warn, false, pct),
         thLine('th_gpu_c', 'GPU', TH.gpu_crit, true, pct)], true
      ), 0, 100, I18N.t("section.gpu_usage") + " · " + I18N.t("section.gpu_window_avg", "窗口均值"));

      // 负载均衡：多卡训练里"一块卡空转、其余打满"（数据加载/通信拖后腿）是最常见也最难
      // 从 8 条交织曲线里看出来的问题——均值 / 峰值 / 最低卡三条线一拉开就一目了然。
      // 单卡时退化为"均值 vs 窗口峰值"：均值 30% 而峰值 100% 说明是脉冲负载，不是空闲。
      if (multi || gpuAnyField(samples, 'util_max')) {
        const aggSeries = [
          { key: 'gpu_agg_avg', label: I18N.t("section.gpu_all_avg", "全卡均值"), color: '#8b5cf6', fmt: fmtPct0, transform: gpuAggOf('util_percent', 'avg', true) },
          { key: 'gpu_agg_peak', label: I18N.t("section.gpu_peak", "窗口峰值"), color: '#f2545b', fmt: fmtPct0, transform: gpuPeakUtil },
        ];
        if (multi) aggSeries.push({ key: 'gpu_agg_min', label: I18N.t("section.gpu_min_card", "最低卡"), color: '#43b6f0', fmt: fmtPct0, transform: gpuAggOf('util_percent', 'min', true) });
        put(gGPU, 'chartGPUBalance', aggSeries, 0, 100, multi
          ? I18N.t("section.gpu_balance", "GPU 负载均衡 · 全卡均值 / 峰值 / 最低卡")
          : I18N.t("section.gpu_avg_peak", "GPU 利用率 · 均值 / 窗口峰值"));
      }

      put(gGPU, 'chartGPUMemPct', withTh(perGPU('gpump', 'mem_percent', fmtPct0, { zeroIfMissing: true }),
        [thLine('th_gpum_w', I18N.t("section.gpu_mem_pct"), TH.gpu_mem_warn, false, pct),
         thLine('th_gpum_c', I18N.t("section.gpu_mem_pct"), TH.gpu_mem_crit, true, pct)], true
      ), 0, 100, I18N.t("section.gpu_mem_pct"));

      // 显存用量：每卡一条"已用"，容量画成一条虚线参照（以前每卡 已用+空闲 两条，8 卡就是
      // 16 条线，而"空闲"= 容量 − 已用，纯属冗余）。
      const vramCap = gpuList.reduce((a, g) => Math.max(a, +g.latest.mem_total || 0), 0);
      put(gGPU, 'chartGPUMem', perGPU('gpumu', 'mem_used', fmtGB, { zeroIfMissing: true, scale: 1 / 1073741824 })
        .concat([refLine('gpu_mem_cap', I18N.t("section.gpu_vram_cap", "显存容量"), gib(vramCap), fmtGB)].filter(Boolean)),
        0, null, I18N.t("section.gpu_vram") + " · " + I18N.t("section.gpu_mem_used"));

      if (gpuAnyField(samples, 'mem_util_percent')) {
        put(gGPU, 'chartGPUMemBW', perGPU('gpubw', 'mem_util_percent', fmtPct0), 0, 100,
          I18N.t("section.gpu_mem_bw", "显存带宽利用率（显存控制器繁忙度）"));
      }

      put(gGPU, 'chartGPUTemp', withTh(perGPU('gput', 'temp', fmtC, { zeroIfMissing: true }),
        [thLine('th_gput_w', I18N.t("section.gpu_temp"), TH.gpu_temp_warn, false, fmtC),
         thLine('th_gput_c', I18N.t("section.gpu_temp"), TH.gpu_temp_crit, true, fmtC)], false
      ), null, null, I18N.t("section.gpu_temp") + " · " + I18N.t("section.gpu_window_peak", "窗口峰值"));

      if (gpuAnyField(samples, 'power_w', true)) {
        const pLimit = gpuList.reduce((a, g) => Math.max(a, +g.latest.power_limit_w || 0), 0);
        put(gGPU, 'chartGPUPower', perGPU('gpupw', 'power_w', fmtW)
          .concat([refLine('gpu_power_limit', I18N.t("section.gpu_power_limit", "功耗上限"), pLimit, fmtW)].filter(Boolean)),
          0, null, I18N.t("section.gpu_power", "GPU 功耗") + " · " + I18N.t("section.gpu_vs_limit", "对比功耗上限"));
      }

      if (gpuAnyField(samples, 'sm_clock_mhz', true)) {
        const clkMax = gpuList.reduce((a, g) => Math.max(a, +g.latest.sm_clock_max_mhz || 0), 0);
        put(gGPU, 'chartGPUClock', perGPU('gpuclk', 'sm_clock_mhz', fmtMHz)
          .concat([refLine('gpu_clk_max', I18N.t("section.gpu_clock_max", "最高频率"), clkMax, fmtMHz)].filter(Boolean)),
          0, null, I18N.t("section.gpu_clock", "SM 频率（下探 = 降频）"));
      }

      // 降频占比只在窗口里真的发生过时才画：一张全 0 的图只会占地方。取最严重的那块卡。
      const thrFields = [
        ['throttle_thermal', I18N.t("section.gpu_thr_thermal", "温度降频"), '#f2545b'],
        ['throttle_power', I18N.t("section.gpu_thr_power", "功耗封顶"), '#f7b23b'],
        ['throttle_hw', I18N.t("section.gpu_thr_hw", "硬件降频"), '#8b5cf6'],
      ].filter(([f]) => gpuAnyField(samples, f, true));
      if (thrFields.length) {
        put(gGPU, 'chartGPUThrottle', thrFields.map(([f, label, color]) => ({
          key: `gputhr_${f}`, label, color, fmt: fmtPct0, transform: gpuAggOf(f, 'max', false, 100),
        })), 0, 100, I18N.t("section.gpu_throttle", "GPU 降频时间占比（取最严重的卡）"));
      }

      if (gpuAnyField(samples, 'fan_percent')) {
        put(gGPU, 'chartGPUFan', perGPU('gpufan', 'fan_percent', fmtPct0), 0, 100, I18N.t("section.gpu_fan", "GPU 风扇转速"));
      }
      if (gpuAnyField(samples, 'proc_count')) {
        put(gGPU, 'chartGPUProcs', perGPU('gpuproc', 'proc_count', fmtCount), 0, null, I18N.t("section.gpu_procs", "GPU 计算进程数"));
      }
      if (gpuAnyField(samples, 'ecc_uncorrected', true)) {
        put(gGPU, 'chartGPUECC', perGPU('gpuecc', 'ecc_uncorrected', fmtCount), 0, null,
          I18N.t("section.gpu_ecc", "不可纠正 ECC 错误（上升 = 显存硬件故障）"));
      }
    }

    // ---------- 业务与任务 ----------
    // 这两组指标由插件/外部系统上报（api_* / task_*），采集端一直在传、时序库一直在存，
    // 页面上却从来没有过。没有数据的主机不画空图。
    if (hasAPI || hasTask) {
      const gBiz = group(I18N.t("group.business", "业务与任务"));
      if (hasAPI) {
        put(gBiz, 'chartAPIAvail', [
          { key: 'api_avail_percent', label: I18N.t("section.api_avail", "接口可用率"), color: '#2fd07a', fmt: pct },
        ], 0, 100, I18N.t("section.api_avail", "接口可用率"));
        put(gBiz, 'chartAPILatency', [
          { key: 'api_avg_resp_ms', label: I18N.t("section.api_avg_label", "平均"), color: '#43b6f0', fmt: fmtMs },
          { key: 'api_p95_resp_ms', label: I18N.t("section.api_p95_label", "P95"), color: '#f2545b', fmt: fmtMs },
        ], 0, null, I18N.t("section.api_latency", "接口响应时间 · 平均 / P95"));
        put(gBiz, 'chartAPIThroughput', [
          { key: 'api_throughput_rps', label: I18N.t("section.api_throughput", "接口吞吐"), color: '#8b5cf6', fmt: v => v.toFixed(1) + ' req/s' },
        ], 0, null, I18N.t("section.api_throughput", "接口吞吐"));
      }
      if (hasTask) {
        put(gBiz, 'chartTask', [
          { key: 'task_fail_count', label: I18N.t("section.task_fail_label", "失败次数"), color: '#f2545b', fmt: fmtCount },
          { key: 'task_timeout_sec', label: I18N.t("section.task_timeout_label", "超时时长"), color: '#f7b23b', fmt: v => v.toFixed(1) + 's' },
        ], 0, null, I18N.t("section.task_health", "定时任务 · 失败次数 / 超时时长"));
      }
    }

    // 窗口概览：曲线之上先给一排数字——当前 / 均值 / P95 / 峰值 / 告警线。
    const sumConns = (sm) => Array.isArray(sm.conns) ? sm.conns.reduce((a, c) => a + (c.count || 0), 0) : null;
    const statsHTML = renderTrendStats([
      { label: I18N.t("section.cpu_usage"), st: trendStat(samples, sm => +sm.cpu_percent), fmt: pct, warn: TH.cpu_warn, crit: TH.cpu_crit },
      { label: I18N.t("section.mem_usage"), st: trendStat(samples, sm => +sm.mem_percent), fmt: pct, warn: TH.mem_warn, crit: TH.mem_crit },
      hasSwap ? { label: I18N.t("section.swap_usage", "交换分区使用率"), st: trendStat(samples, sm => +sm.swap_percent), fmt: pct, warn: 0, crit: 0 } : null,
      { label: I18N.t("section.disk_usage") + " · " + I18N.t("section.disk_agg", "聚合"), st: trendStat(samples, sm => +sm.disk_percent), fmt: pct, warn: TH.disk_warn, crit: TH.disk_crit },
      hasIOUtil ? { label: I18N.t("section.disk_io_util", "磁盘 IO 饱和度"), st: trendStat(samples, sm => +sm.disk_io_util_percent), fmt: pct, warn: TH.diskio_warn, crit: TH.diskio_crit } : null,
      { label: I18N.t("section.load_1m_label"), st: trendStat(samples, sm => +sm.load1), fmt: v => v.toFixed(2),
        warn: cores > 0 ? cores * (+TH.load_warn || 0) : 0, crit: cores > 0 ? cores * (+TH.load_crit || 0) : 0 },
      { label: I18N.t("section.net_recv"), st: trendStat(samples, sm => +sm.net_recv_rate), fmt: fmtRate, warn: 0, crit: 0 },
      { label: I18N.t("section.net_send"), st: trendStat(samples, sm => +sm.net_sent_rate), fmt: fmtRate, warn: 0, crit: 0 },
      hasConns ? { label: I18N.t("section.conn_total", "连接总数"), st: trendStat(samples, sumConns), fmt: fmtCount, warn: TH.conn_warn, crit: TH.conn_crit } : null,
      { label: I18N.t("section.proc_count_label", "进程数"), st: trendStat(samples, sm => +sm.proc_count), fmt: fmtCount, warn: 0, crit: 0 },
      hasUptime ? { label: I18N.t("section.uptime_label", "已运行"), st: trendStat(samples, sm => sm.uptime != null ? (+sm.uptime) / 3600 : null), fmt: fmtHours, warn: 0, crit: 0 } : null,
      hasAPI ? { label: I18N.t("section.api_avail", "接口可用率"), st: trendStat(samples, sm => +sm.api_avail_percent), fmt: pct, warn: 0, crit: 0 } : null,
      hasAPI ? { label: I18N.t("section.api_p95_label", "P95") + " · " + I18N.t("section.api_latency_short", "接口延时"), st: trendStat(samples, sm => +sm.api_p95_resp_ms), fmt: fmtMs, warn: 0, crit: 0 } : null,
      // GPU：多卡取"全卡均值 / 最热的卡 / 显存最满的卡 / 功耗合计"，并给出近期变化。
      hasGPU ? { label: I18N.t("section.gpu_usage") + " · " + I18N.t("section.gpu_all_avg", "全卡均值"), st: trendStat(samples, gpuAggOf('util_percent', 'avg', true)), fmt: pct, warn: TH.gpu_warn, crit: TH.gpu_crit, delta: true } : null,
      hasGPU ? { label: I18N.t("section.gpu_mem_pct") + " · " + I18N.t("section.gpu_max_card", "最高卡"), st: trendStat(samples, gpuAggOf('mem_percent', 'max', true)), fmt: pct, warn: TH.gpu_mem_warn, crit: TH.gpu_mem_crit, delta: true } : null,
      hasGPU && gpuAnyField(samples, 'temp', true) ? { label: I18N.t("section.gpu_temp") + " · " + I18N.t("section.gpu_max_card", "最高卡"), st: trendStat(samples, gpuAggOf('temp', 'max', false)), fmt: v => v.toFixed(0) + '℃', warn: TH.gpu_temp_warn, crit: TH.gpu_temp_crit, delta: true } : null,
      hasGPU && gpuAnyField(samples, 'power_w', true) ? { label: I18N.t("section.gpu_power", "GPU 功耗") + " · " + I18N.t("section.gpu_sum", "合计"), st: trendStat(samples, gpuAggOf('power_w', 'sum', false)), fmt: v => v.toFixed(0) + ' W', warn: 0, crit: 0, delta: true } : null,
    ]);
    const gpuStatusHTML = hasGPU ? renderGPUStatusTable(detailHostLatest()) : "";

    const wrap = id => `<div class="chart-wrap" data-lazy-chart="${id}"><canvas id="${id}" width="1000" height="240"></canvas>` +
      `<button class="chart-enlarge" data-chart="${id}" title="${I18N.t('ui.zoom_preview')}"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M15 3h6v6M9 21H3v-6M21 3l-7 7M3 21l7-7"/></svg></button></div>`;
    const chartCount = groups.reduce((a, g) => a + g.ids.length, 0);
    body.innerHTML = `
      ${renderDetailToolbar(from, to)}
      ${historySourceBanner(src, srcReason)}
      ${statsHTML}
      <div class="chart-container">
        ${groups.filter(g => g.ids.length).map(g =>
          `<div class="chart-group-title">${esc(g.title)}</div>` + g.ids.map(wrap).join("") +
          (g.isGPU ? gpuStatusHTML : "")
        ).join("")}
      </div>
      <div class="hint">${I18N.t("section.sample_points")}: ${samples.length} · ${I18N.t("section.granularity")}: ${gran} · ${I18N.t("section.chart_count", "图表")}: ${chartCount}${coverHint}${srcHint}</div>
    `;

    if (!load.isCurrent()) return;

    // Shared forecast once for all charts — avoids N racing POSTs painting stale canvases.
    const fcOn = typeof isChartForecastOn === "function" && isChartForecastOn("host-detail");
    if (fcOn && typeof enrichSharedForecast === "function") {
      const allSeries = [];
      Object.keys(DETAIL_CHART_PENDING).forEach(cid => {
        const sp = DETAIL_CHART_PENDING[cid];
        // 阈值线是常量，不参与预测：把 th_* 送进预测接口，轻则白算一遍，重则让整批预测
        // 因为一个服务端认不出的字段名失败，连带真实曲线的预测一起没有。
        if (sp && sp.series) allSeries.push(...sp.series.filter(x => x && x.kind !== "threshold"));
      });
      const fcMethod = typeof getChartForecastModel === "function" ? getChartForecastModel("host-detail") : "auto";
      const en = await enrichSharedForecast(samples, allSeries, {
        forecast: true,
        signal: load.signal,
        isCurrent: () => load.isCurrent(),
        method: fcMethod,
        forecastScope: "host-detail",
        hostId: DETAIL_HOST_ID
      });
      if (!load.isCurrent() || (en && en.stale)) return;
      DETAIL_SHARED_FC = en;
      // Surface which model actually ran (helps verify model switching).
      try {
        const meta = en && en.meta;
        const hint = meta && (meta.message || meta.Message);
        const hintEl = body.querySelector(".hint");
        if (hintEl && hint) {
          hintEl.textContent = `${I18N.t("section.sample_points")}: ${samples.length} · ${I18N.t("section.granularity")}: ${gran} · ${hint}`;
        }
      } catch (_) {}
    }

    DETAIL_CHARTS = {};
    mountDetailLazyCharts(body, load.seq, load);
  } catch (e) {
    if (e && (e.name === "AbortError" || e.message === "The user aborted a request.")) return;
    if (!load.isCurrent()) return;
    body.innerHTML = `${renderDetailToolbar(from, to)}<div class="empty-line">加载失败: ${esc(e)}</div>`;
  }
}

let DETAIL_CHART_IO = null;
let DETAIL_CHART_PENDING = {};

/** 视口进入时才 createChart；首屏可见的图表立即绘制（无入场动画）。 */
function mountDetailLazyCharts(root, loadSeq, loadHandle) {
  const seq = loadSeq != null ? loadSeq : DETAIL_LOAD_SEQ;
  const isCurrent = () => {
    if (loadHandle && typeof loadHandle.isCurrent === "function") return loadHandle.isCurrent();
    return seq === DETAIL_LOAD_SEQ;
  };
  const mountOne = async (id) => {
    if (!isCurrent()) return;
    const spec = DETAIL_CHART_PENDING[id];
    if (!spec || DETAIL_CHARTS[id]) return;
    delete DETAIL_CHART_PENDING[id];
    const fcOn = typeof isChartForecastOn === "function" && isChartForecastOn("host-detail");
    const legendMode = fcOn ? "wrap" : "dash";
    const chartOpts = { title: spec.title, noEntrance: true, cssH: 220, legendMode, forecastScope: "host-detail",
      axisFrom: spec.axisFrom || 0, axisTo: spec.axisTo || 0,
      _fcBase: { samples: spec.samples, series: spec.series, yMin: spec.yMin, yMax: spec.yMax, title: spec.title,
        axisFrom: spec.axisFrom || 0, axisTo: spec.axisTo || 0,
        reload: { hostId: DETAIL_HOST_ID, mode: "fields", forecastScope: "host-detail" } } };
    if (fcOn && DETAIL_SHARED_FC && typeof sliceForecastForChart === "function") {
      if (!isCurrent()) return;
      const sliced = sliceForecastForChart(DETAIL_SHARED_FC, spec.series, spec.samples);
      if (!isCurrent()) return;
      if (sliced && sliced.samples && sliced.samples.length) {
        DETAIL_CHARTS[id] = createChart(id, sliced.samples, sliced.series, spec.yMin, spec.yMax,
          Object.assign({}, chartOpts, { nowTs: sliced.nowTs || 0 }));
      } else {
        DETAIL_CHARTS[id] = createChart(id, spec.samples, spec.series, spec.yMin, spec.yMax, chartOpts);
      }
    } else if (fcOn && typeof createChartWithForecast === "function") {
      const ch = await createChartWithForecast(id, spec.samples, spec.series, spec.yMin, spec.yMax, Object.assign({}, chartOpts, {
        forecast: true, forecastScope: "host-detail",
        signal: loadHandle && loadHandle.signal,
        isCurrent
      }));
      if (!isCurrent()) return;
      DETAIL_CHARTS[id] = ch;
    } else {
      DETAIL_CHARTS[id] = createChart(id, spec.samples, spec.series, spec.yMin, spec.yMax, chartOpts);
    }
  };
  const wraps = root.querySelectorAll("[data-lazy-chart]");
  if (!("IntersectionObserver" in window)) {
    wraps.forEach(el => mountOne(el.dataset.lazyChart));
    return;
  }
  DETAIL_CHART_IO = new IntersectionObserver((entries) => {
    entries.forEach(en => {
      if (!en.isIntersecting) return;
      const id = en.target.dataset.lazyChart;
      mountOne(id);
      DETAIL_CHART_IO.unobserve(en.target);
    });
  }, { root: null, rootMargin: "120px 0px", threshold: 0.01 });
  wraps.forEach(el => {
    // 首屏已在视口内的直接绘制，其余交给观察器（滚动时再画）。
    const rect = el.getBoundingClientRect();
    if (rect.top < window.innerHeight + 80 && rect.bottom > -40) mountOne(el.dataset.lazyChart);
    else DETAIL_CHART_IO.observe(el);
  });
}

// 详情弹窗事件委托：放大按钮 + 时间范围切换
// 重复主机横幅的按钮（横幅是重渲染出来的，故走事件委托）。
// 清理后强制刷新主机列表：记录已被删掉，页面必须跟着更新。
dupBindPanel("hostDupBar", () => refresh());
// 首屏拉一次重复分组；有则在下一次渲染时显示横幅
loadDuplicates(() => {
  const bar = $("hostDupBar");
  if (bar) bar.innerHTML = dupBannerHTML();
});

document.addEventListener("chart-forecast-toggle", (ev) => {
  if (ev.detail && ev.detail.scope === "host-detail" && DETAIL_HOST_ID) loadAndRenderCharts();
});

safeAddEventListener("detailBody", "click", e => {
  // 趋势 → 远程终端 / 远程桌面。趋势弹窗不关：终端/桌面盖在它上面，退出后回到原来那张图。
  if (e.target.closest("[data-detail-term]")) {
    if (typeof openTerminal === "function") openTerminal(DETAIL_HOST_ID, DETAIL_HOST_NAME);
    return;
  }
  if (e.target.closest("[data-detail-desktop]")) {
    if (typeof openDesktop === "function") openDesktop(DETAIL_HOST_ID, DETAIL_HOST_NAME);
    return;
  }
  const en = e.target.closest(".chart-enlarge");
  if (en) {
    const id = en.dataset.chart;
    // 懒加载尚未触发时，放大前先强制挂载该图。
    if (!DETAIL_CHARTS[id] && DETAIL_CHART_PENDING[id]) {
      const spec = DETAIL_CHART_PENDING[id];
      delete DETAIL_CHART_PENDING[id];
      const fcOn = typeof isChartForecastOn === "function" && isChartForecastOn("host-detail");
      const finish = (ch) => { if (ch) { DETAIL_CHARTS[id] = ch; openChartZoom(ch); } };
      const chartOpts = { title: spec.title, noEntrance: true, cssH: 220, legendMode: fcOn ? "wrap" : "dash",
        forecastScope: "host-detail",
        _fcBase: { samples: spec.samples, series: spec.series, yMin: spec.yMin, yMax: spec.yMax, title: spec.title,
          reload: { hostId: DETAIL_HOST_ID, mode: "fields", forecastScope: "host-detail" } } };
      if (fcOn && DETAIL_SHARED_FC && typeof sliceForecastForChart === "function") {
        const sliced = sliceForecastForChart(DETAIL_SHARED_FC, spec.series, spec.samples);
        if (sliced && sliced.samples && sliced.samples.length) {
          finish(createChart(id, sliced.samples, sliced.series, spec.yMin, spec.yMax,
            Object.assign({}, chartOpts, { nowTs: sliced.nowTs || 0 })));
        } else {
          finish(createChart(id, spec.samples, spec.series, spec.yMin, spec.yMax, chartOpts));
        }
        return;
      }
      if (fcOn && typeof createChartWithForecast === "function") {
        createChartWithForecast(id, spec.samples, spec.series, spec.yMin, spec.yMax, Object.assign({}, chartOpts, {
          forecast: true, forecastScope: "host-detail",
          isCurrent: () => true
        })).then(finish);
        return;
      }
      finish(createChart(id, spec.samples, spec.series, spec.yMin, spec.yMax, chartOpts));
      return;
    }
    const ch = DETAIL_CHARTS[id];
    if (ch) openChartZoom(ch);
    return;
  }
  // AI 分析主机趋势
  if (e.target.closest("#detailAIBtn")) {
    analyzeHostDetailAI();
    return;
  }
  // 自定义时间范围：展开/收起面板
  const tog = e.target.closest("[data-custom-toggle]");
  if (tog) {
    const panel = $("detailCustomPanel");
    if (panel) { panel.hidden = !panel.hidden; if (!panel.hidden) { const f = $("detailCustomFrom"); if (f) f.focus(); } }
    return;
  }
  // 自定义时间范围：应用
  if (e.target.closest("[data-custom-apply]")) { applyDetailCustomRange(); return; }
  const btn = e.target.closest(".chip-btn[data-range]");
  if (!btn) return;
  const next = parseInt(btn.dataset.range, 10);
  if (!Number.isFinite(next) || next <= 0) return;
  DETAIL_CUSTOM = null; // 切回预设跨度
  if (DETAIL_TIME_RANGE !== next) DETAIL_ANCHOR = null; // 新预设 → 重建冻结窗口
  DETAIL_TIME_RANGE = next;
  loadAndRenderCharts();
});

function analyzeHostDetailAI() {
  if (typeof openAIAssist !== "function") {
    if (typeof toast === "function") toast(I18N.t("assist.unavailable", "AI 面板未就绪"), "err");
    return;
  }
  const samples = DETAIL_SAMPLES || [];
  if (!samples.length) {
    if (typeof toast === "function") toast(I18N.t("empty.no_history", "暂无历史数据"), "err");
    return;
  }
  const first = samples[0], last = samples[samples.length - 1];
  const avg = (key) => {
    let s = 0, n = 0;
    samples.forEach(x => { if (typeof x[key] === "number") { s += x[key]; n++; } });
    return n ? (s / n) : 0;
  };
  const max = (key) => samples.reduce((m, x) => Math.max(m, typeof x[key] === "number" ? x[key] : 0), 0);
  const lines = [
    `主机：${DETAIL_HOST_NAME || DETAIL_HOST_ID}（id=${DETAIL_HOST_ID}）`,
    `样本数：${samples.length}，时间范围：约 ${((last.ts || last.timestamp || 0) - (first.ts || first.timestamp || 0)) / 3600} 小时`,
    `CPU：均值 ${avg("cpu_percent").toFixed(1)}% · 峰值 ${max("cpu_percent").toFixed(1)}% · 当前 ${(last.cpu_percent || 0).toFixed(1)}%`,
    `内存：均值 ${avg("mem_percent").toFixed(1)}% · 峰值 ${max("mem_percent").toFixed(1)}% · 当前 ${(last.mem_percent || 0).toFixed(1)}%`,
    `磁盘：均值 ${avg("disk_percent").toFixed(1)}% · 峰值 ${max("disk_percent").toFixed(1)}% · 当前 ${(last.disk_percent || 0).toFixed(1)}%`,
    `负载：当前 load1=${(last.load1 || 0).toFixed(2)} load5=${(last.load5 || 0).toFixed(2)} load15=${(last.load15 || 0).toFixed(2)}`,
  ];
  if (Array.isArray(last.gpus) && last.gpus.length) {
    lines.push("GPU：" + last.gpus.map(g => `${gpuLabelOf(g)} util=${(g.util_percent || 0).toFixed(0)}%` +
      (g.util_max ? ` peak=${(+g.util_max).toFixed(0)}%` : "") + ` mem=${(g.mem_percent || 0).toFixed(0)}%` +
      (g.temp ? ` temp=${(+g.temp).toFixed(0)}C` : "") + (g.power_w ? ` power=${(+g.power_w).toFixed(0)}W${g.power_limit_w ? "/" + (+g.power_limit_w).toFixed(0) + "W" : ""}` : "") +
      ((g.throttle_reasons || []).length ? ` throttle=${g.throttle_reasons.join("+")}` : "")).join("；"));
  }
  openAIAssist({
    task: "chart_analysis",
    title: "AI 主机分析 · " + (DETAIL_HOST_NAME || DETAIL_HOST_ID),
    mode: "analyze",
    context: lines.join("\n"),
    hint: I18N.t("hosts.ai_analyzing", "AI 正在解读主机近期指标…"),
  });
}

// 读取两个 datetime-local 输入，校验后按自定义绝对时间范围重新拉取并渲染
function applyDetailCustomRange() {
  applyCustomRangeFromInputs($("detailCustomFrom"), $("detailCustomTo"), (from, to) => {
    DETAIL_CUSTOM = { from, to };
    DETAIL_ANCHOR = null;
    loadAndRenderCharts();
  });
}

/* ---------- Canvas 折线图（交互：悬停十字线 + 数值气泡 / 框选放大 / 双击还原 / 点击放大预览） ---------- */
let DETAIL_CHARTS = {};

function chartTipEl() {
  let t = $("chartTip");
  if (!t) { t = document.createElement("div"); t.id = "chartTip"; t.className = "chart-tip"; document.body.appendChild(t); }
  return t;
}
function hideChartTip() { const t = $("chartTip"); if (t) t.style.display = "none"; }

function seriesVal(s, sample) {
  const v = s.transform ? s.transform(sample) : sample[s.key];
  return (v === null || v === undefined || isNaN(v)) ? null : v;
}

// seriesPathCommands — 折线或「穿过采样点」的 Catmull-Rom 曲线（控制点 Y 钳制到段内，避免虚高/虚低尖峰）。
// 描边与填充必须共用同一套指令，否则会出现「点/Tooltip 在峰值、实线却矮一截」的幽灵峰。
function seriesPathCommands(ctx, pts, smooth) {
  if (!pts || pts.length < 2) return;
  ctx.moveTo(pts[0].x, pts[0].y);
  const useSmooth = !!smooth && pts.length > 12;
  if (!useSmooth) {
    for (let i = 1; i < pts.length; i++) ctx.lineTo(pts[i].x, pts[i].y);
    return;
  }
  for (let i = 0; i < pts.length - 1; i++) {
    const p0 = pts[Math.max(0, i - 1)];
    const p1 = pts[i];
    const p2 = pts[i + 1];
    const p3 = pts[Math.min(pts.length - 1, i + 2)];
    let cp1x = p1.x + (p2.x - p0.x) / 6;
    let cp1y = p1.y + (p2.y - p0.y) / 6;
    let cp2x = p2.x - (p3.x - p1.x) / 6;
    let cp2y = p2.y - (p3.y - p1.y) / 6;
    const yLo = Math.min(p1.y, p2.y), yHi = Math.max(p1.y, p2.y);
    cp1y = Math.max(yLo, Math.min(yHi, cp1y));
    cp2y = Math.max(yLo, Math.min(yHi, cp2y));
    ctx.bezierCurveTo(cp1x, cp1y, cp2x, cp2y, p2.x, p2.y);
  }
}
function smoothPath(ctx, pts) {
  if (!pts || pts.length < 2) return;
  ctx.beginPath();
  seriesPathCommands(ctx, pts, true);
}

// drawChartEmpty — 在 Canvas 上绘制空状态插画
function drawChartEmpty(ctx, w, h, message) {
  ctx.clearRect(0, 0, w, h);
  const cssVar = name => getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  const txtColor = cssVar("--muted") || "#8a95a8";
  const lineColor = cssVar("--line2") || "#2c3442";
  const cx = w / 2, cy = h / 2;

  // 淡色折线图标轮廓
  ctx.strokeStyle = lineColor; ctx.lineWidth = 1.2; ctx.setLineDash([3, 4]); ctx.lineCap = "round";
  const iconPts = [{x: cx - 50, y: cy + 10}, {x: cx - 18, y: cy - 14}, {x: cx + 14, y: cy + 6}, {x: cx + 46, y: cy - 20}];
  ctx.beginPath(); ctx.moveTo(iconPts[0].x, iconPts[0].y);
  for (let i = 1; i < iconPts.length; i++) ctx.lineTo(iconPts[i].x, iconPts[i].y);
  ctx.stroke(); ctx.setLineDash([]);

  // 数据点
  iconPts.forEach(p => { ctx.fillStyle = lineColor; ctx.beginPath(); ctx.arc(p.x, p.y, 2.5, 0, Math.PI * 2); ctx.fill(); });

  // 居中提示文字
  ctx.fillStyle = txtColor; ctx.font = "13px -apple-system, 'Segoe UI', 'PingFang SC', sans-serif"; ctx.textAlign = "center";
  ctx.fillText(message, cx, cy + 40);
}

// createChart builds an interactive line chart on a canvas and returns its
// state. The state (samples/series/visible-window) lives on canvas._chart so a
// single set of event listeners always drives the current chart.
// sizeChartCanvas makes a canvas crisp on HiDPI screens: the pixel buffer is
// scaled by devicePixelRatio while all chart code keeps working in CSS pixels.
// cssH fixes the display height so a chart looks right at any column width
// (full-width or the two-up grid). Returns the logical {W,H,dpr} to draw within.
function sizeChartCanvas(canvas, cssH) {
  const dpr = Math.min(window.devicePixelRatio || 1, 2); // cap at 2 to bound memory
  const cssW = Math.round(canvas.getBoundingClientRect().width) || 1000;
  canvas.style.height = cssH + "px";
  canvas.width = Math.max(1, Math.round(cssW * dpr));
  canvas.height = Math.max(1, Math.round(cssH * dpr));
  canvas.getContext("2d").setTransform(dpr, 0, 0, dpr, 0, 0);
  return { W: cssW, H: cssH, dpr };
}

// resizeAllCharts re-fits every live chart to its current column width.
// Walks all canvases with `_chart` so HW/API/SNMP/NetFlow/SLO/AI charts are included
// (not only DETAIL_CHARTS / CHK_CHARTS registries).
function resizeAllCharts() {
  const seen = new Set();
  document.querySelectorAll("canvas").forEach(canvas => {
    const st = canvas._chart;
    if (!st || !canvas.isConnected || seen.has(st)) return;
    seen.add(st);
    // Only grow with container; never shrink to CSS aspect-ratio collapse (~110px).
    const boxH = Math.round(canvas.getBoundingClientRect().height) || 0;
    if (boxH > (st.cssH || 210) && Math.abs(boxH - (st.cssH || 0)) > 8) st.cssH = boxH;
    const d = sizeChartCanvas(canvas, st.cssH || 220);
    st.W = d.W; st.H = d.H; st.dpr = d.dpr;
    drawChart(st);
  });
  if (typeof DashCharts !== "undefined") {
    try { DashCharts.resizeAll(document); } catch (e) {}
  }
}
let _chartResizeTimer = null;
window.addEventListener("resize", () => {
  clearTimeout(_chartResizeTimer);
  _chartResizeTimer = setTimeout(resizeAllCharts, 150);
});

function createChart(canvasId, allSamples, series, yMin = null, yMax = null, opts = {}) {
  const canvas = $(canvasId);
  if (!canvas) return null;
  // Prefer explicit cssH. Bare <canvas width=1000 height=240> + CSS width:100% shrinks
  // by aspect ratio (~110px) — never treat that as intentional panel height.
  const measured = Math.round(canvas.getBoundingClientRect().height) || 0;
  const defaultH = opts.isZoom ? 440 : 220;
  let cssH = opts.cssH > 0 ? opts.cssH : defaultH;
  if (!opts.cssH) {
    if (opts.useMeasuredH && measured > 40) cssH = measured;
    else if (measured >= defaultH) cssH = measured; // already sized by parent/style
  }
  const dim = sizeChartCanvas(canvas, cssH);
  if (!allSamples || !allSamples.length) {
    drawChartEmpty(canvas.getContext("2d"), dim.W, dim.H, I18N.t("empty.no_trend_data", "暂无趋势数据"));
    return null;
  }
  allSamples = downsampleChartSamples(allSamples, 720);
  // Fixed-axis charts with zero finite points → empty state (avoid misleading 50–100% blank axes).
  if (yMin !== null && yMax !== null) {
    let any = false;
    for (const s of (series || [])) {
      for (const sm of allSamples) {
        const v = seriesVal(s, sm);
        if (v !== null) { any = true; break; }
      }
      if (any) break;
    }
    if (!any) {
      drawChartEmpty(canvas.getContext("2d"), dim.W, dim.H, I18N.t("empty.no_trend_data", "暂无趋势数据"));
      return null;
    }
  }
  const nSeries = (series || []).length;
  // Auto compact legend: many series or short canvas → never use full "当前/峰值" rows.
  // wrap = compact labels but up to 2 rows (forecast doubles series count).
  const legendMode = opts.legendMode || ((nSeries >= 4 || cssH < 220) ? "dash" : "full");
  const state = {
    canvas, ctx: canvas.getContext("2d"),
    W: dim.W, H: dim.H, dpr: dim.dpr, cssH,
    all: allSamples, series, yMin, yMax,
    title: opts.title || "", isZoom: !!opts.isZoom,
    legendMode, // full | dash | wrap
    nowTs: opts.nowTs || 0, // realtime|forecast boundary (unix sec)
    axisFrom: +opts.axisFrom || 0,
    axisTo: +opts.axisTo || 0,
    forecastScope: opts.forecastScope || "",
    _fcBase: opts._fcBase || null,
    reload: opts.reload || (opts._fcBase && opts._fcBase.reload) || null,
    i0: 0, i1: allSamples.length - 1,
    hover: -1, drag: false, downX: null, curX: null, moved: false,
    pad: { top: 22, right: 18, bottom: 28, left: 56 },
  };
  canvas._chart = state;

  // 默认直接绘制；详情弹窗等场景传 noEntrance 跳过入场动画，避免一次打开十多张图连环重绘卡顿。
  drawChart(state);
  if (!opts.noEntrance) {
    state._entranceStart = performance.now();
    state._entranceDur = 400;
    requestAnimationFrame(function entranceStep(now) {
      state._entranceP = Math.min(1, (now - state._entranceStart) / state._entranceDur);
      drawChart(state);
      if (state._entranceP < 1) requestAnimationFrame(entranceStep);
    });
  }

  attachChartEvents(canvas);
  return state;
}

function drawChart(state) {
  const { ctx, canvas, series, pad } = state;
  // Draw in CSS pixels; the buffer is dpr-scaled so lines/text are crisp on HiDPI.
  ctx.setTransform(state.dpr || 1, 0, 0, state.dpr || 1, 0, 0);
  const w = state.W || canvas.width, h = state.H || canvas.height;
  const vis = state.all.slice(state.i0, state.i1 + 1);
  const n = vis.length;
  ctx.clearRect(0, 0, w, h);

  const cssVar = name => getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  const gridColor = cssVar("--line2") || "rgba(43,53,71,.5)";
  const labelColor = cssVar("--muted") || "#8a95a8";
  const txtColor = cssVar("--txt") || "#e8eef6";
  const panelBg = cssVar("--panel") || cssVar("--bg2") || "#111621";
  const legendBg = (() => {
    // Prefer a readable translucent panel color; avoid "#xxx"+"99" when var empty.
    if (panelBg.startsWith("#") && (panelBg.length === 7 || panelBg.length === 4)) {
      return panelBg.length === 7 ? panelBg + "e6" : panelBg;
    }
    return "rgba(17,22,33,.88)";
  })();

  // Y range (fixed when yMin/yMax given, else padded auto-range)
  let dMin = state.yMin !== null ? state.yMin : Infinity;
  let dMax = state.yMax !== null ? state.yMax : -Infinity;
  series.forEach(s => vis.forEach(sm => {
    const v = seriesVal(s, sm);
    if (v !== null) { dMin = Math.min(dMin, v); dMax = Math.max(dMax, v); }
  }));
  if (dMin === Infinity) dMin = 0;
  if (dMax === -Infinity) dMax = state.yMax !== null ? state.yMax : 100;
  // Headroom so peaks sit clearly inside the plot (not glued to the top edge).
  if (state.yMin === null) dMin = Math.max(0, dMin - (dMax - dMin) * 0.04);
  if (state.yMax === null) {
    const span = Math.max(dMax - dMin, Math.abs(dMax) * 0.01, 1);
    dMax = dMax + span * 0.12;
  }
  if (dMax <= dMin) dMax = dMin + 1;
  const yRange = dMax - dMin;

  ctx.font = "10.5px 'SF Mono', 'Cascadia Code', 'JetBrains Mono', Consolas, monospace";
  let maxLabelW = 0;
  for (let i = 0; i <= 4; i++) {
    const val = dMax - (yRange / 4) * i;
    const lab = series[0] && series[0].fmt ? series[0].fmt(val) : val.toFixed(1);
    maxLabelW = Math.max(maxLabelW, ctx.measureText(lab).width);
  }
  const tFirst = vis.length ? +(vis[0].timestamp || 0) : 0;
  const tLast = vis.length ? +(vis[vis.length - 1].timestamp || 0) : 0;
  const timeSpan = Math.max(0, tLast - tFirst);
  pad.right = 14;
  pad.bottom = timeSpan > 6 * 3600 ? 28 : 26;
  pad.left = Math.max(48, Math.ceil(maxLabelW) + 12);

  // —— Layout: title + legend reserved ABOVE the plot (never overlay series) ——
  const dashLegend = state.legendMode === "dash" || state.legendMode === "wrap";
  const maxCompactLines = state.legendMode === "wrap" ? 2 : 1;
  const titleH = state.title ? 16 : 0;
  const legFont = "10.5px -apple-system, 'Segoe UI', 'PingFang SC', sans-serif";
  const truncLeg = (s, maxN) => {
    s = String(s || "");
    if (s.length <= maxN) return s;
    return s.slice(0, Math.max(1, maxN - 1)) + "…";
  };
  const buildLegend = (compact) => {
    const lines = [];
    let line = { items: [], x: 0 };
    const maxW = Math.max(80, w - pad.left - pad.right - 8);
    const maxItems = compact ? Math.min(series.length, state.legendMode === "wrap" ? 16 : 8) : series.length;
    ctx.font = legFont;
    for (let sIdx = 0; sIdx < maxItems; sIdx++) {
      const s = series[sIdx];
      const vals = [];
      vis.forEach(sm => { const v = seriesVal(s, sm); if (v !== null) vals.push(v); });
      const cur = vals.length ? vals[vals.length - 1] : 0;
      const peak = vals.length ? Math.max(...vals) : 0;
      const fmtV = v => s.fmt ? s.fmt(v) : v.toFixed(1);
      let labelText = compact
        ? truncLeg(s.label || ("#" + (sIdx + 1)), 14)
        : `${s.label}  当前 ${fmtV(cur)} · 峰值 ${fmtV(peak)}`;
      const itemW = ctx.measureText(labelText).width + 26;
      if (line.items.length && line.x + itemW > maxW) {
        lines.push(line);
        line = { items: [], x: 0 };
        if (compact && lines.length >= maxCompactLines) break;
      }
      if (compact && lines.length >= maxCompactLines && line.items.length && line.x + itemW > maxW) break;
      line.items.push({ color: s.color, labelText, w: itemW });
      line.x += itemW;
    }
    if (compact && series.length > line.items.length + lines.reduce((a, l) => a + l.items.length, 0)) {
      const shown = lines.reduce((a, l) => a + l.items.length, 0) + line.items.length;
      const more = `+${series.length - shown}`;
      const mw = ctx.measureText(more).width + 20;
      if (line.x + mw <= maxW || !line.items.length) {
        line.items.push({ color: labelColor, labelText: more, w: mw });
        line.x += mw;
      }
    }
    if (line.items.length) lines.push(line);
    return lines;
  };

  let useCompact = dashLegend;
  let legendLines = buildLegend(useCompact);
  const minPlotH = state.isZoom ? 120 : 72;
  let legendBand = legendLines.length ? legendLines.length * (useCompact ? 15 : 17) + 6 : 0;
  // Prefer compact over overlapping; then drop legend entirely rather than paint over series.
  if (!useCompact && titleH + legendBand + pad.bottom + minPlotH > h) {
    useCompact = true;
    legendLines = buildLegend(true);
    legendBand = legendLines.length ? legendLines.length * 15 + 6 : 0;
  }
  while (legendLines.length && titleH + legendBand + pad.bottom + minPlotH > h) {
    if (legendLines.length > 1) {
      legendLines.pop();
    } else {
      legendLines = []; // hard rule: never overlay legend on the plot
    }
    legendBand = legendLines.length ? legendLines.length * (useCompact ? 15 : 17) + 6 : 0;
  }

  pad.top = titleH + legendBand + (state.title || legendLines.length ? 4 : 8);
  // Final safety: keep min plot height without pulling pad.top under the legend band.
  if (h - pad.top - pad.bottom < minPlotH && legendLines.length) {
    legendLines = [];
    legendBand = 0;
    pad.top = titleH + 8;
  }
  if (h - pad.top - pad.bottom < 40) {
    pad.top = Math.max(titleH + 4, 8);
  }

  const cw = Math.max(40, w - pad.left - pad.right);
  const ch = Math.max(32, h - pad.top - pad.bottom);
  state.dataMin = dMin; state.dataMax = dMax; state._cw = cw; state._ch = ch; state._n = n;
  state._plot = { x: pad.left, y: pad.top, w: cw, h: ch };

  // 仅当存在「现在」之后的预测采样点时才居中拆分；否则不预留未来空白
  let axisT0 = n ? vis[0].timestamp : 0, axisT1 = n ? vis[n - 1].timestamp : 1;
  const zoomed = state.i0 > 0 || state.i1 < (state.all.length - 1);
  if (!state.nowTs && !zoomed && state.axisFrom > 0 && state.axisTo > state.axisFrom) {
    axisT0 = state.axisFrom;
    axisT1 = state.axisTo;
  }
  if (state.nowTs && n >= 2) {
    const nowTs = +state.nowTs;
    const t0 = vis[0].timestamp, t1 = vis[n - 1].timestamp;
    if (nowTs >= t0 && t1 > nowTs + 1) {
      const half = Math.max(nowTs - t0, t1 - nowTs, 1);
      axisT0 = nowTs - half;
      axisT1 = nowTs + half;
    } else {
      state.nowTs = 0; // 无未来预测点时清除中轴，避免右侧空白
    }
  }
  state._axisT0 = axisT0; state._axisT1 = axisT1;
  const xAt = i => {
    if (axisT1 > axisT0 && vis[i]) {
      const ts = +(vis[i].timestamp || 0);
      return pad.left + ((ts - axisT0) / (axisT1 - axisT0)) * cw;
    }
    return pad.left + (n <= 1 ? 0 : (i / (n - 1)) * cw);
  };
  const yAt = v => {
    const y = pad.top + ch - ((v - dMin) / yRange) * ch;
    return Math.max(pad.top, Math.min(pad.top + ch, y));
  };

  // Title band
  if (state.title) {
    ctx.textAlign = "left";
    ctx.fillStyle = txtColor;
    ctx.font = "600 11.5px -apple-system, 'Segoe UI', 'PingFang SC', sans-serif";
    ctx.fillText(state.title, pad.left, 12);
  }

  // Legend band (between title and plot)
  if (legendLines.length) {
    const legendY0 = titleH + 2;
    let legendBgW = 0;
    legendLines.forEach(line => { legendBgW = Math.max(legendBgW, line.x); });
    ctx.fillStyle = legendBg;
    const bgH = legendLines.length * (useCompact ? 15 : 17) + 4;
    if (typeof ctx.roundRect === "function") {
      ctx.beginPath();
      ctx.roundRect(pad.left, legendY0 - 1, Math.min(legendBgW + 8, cw), bgH, 5);
      ctx.fill();
    } else {
      ctx.fillRect(pad.left, legendY0 - 1, Math.min(legendBgW + 8, cw), bgH);
    }
    let ly = legendY0 + 2;
    ctx.font = legFont;
    legendLines.forEach(line => {
      let lx = pad.left + 4;
      line.items.forEach(item => {
        ctx.fillStyle = item.color;
        if (typeof ctx.roundRect === "function") {
          ctx.beginPath(); ctx.roundRect(lx, ly, 9, 9, 2); ctx.fill();
        } else {
          ctx.fillRect(lx, ly, 9, 9);
        }
        ctx.fillStyle = txtColor;
        ctx.textAlign = "left";
        ctx.fillText(item.labelText, lx + 13, ly + 8);
        lx += item.w;
      });
      ly += useCompact ? 15 : 17;
    });
  }

  // Grid + Y labels
  ctx.strokeStyle = gridColor; ctx.lineWidth = 0.5; ctx.setLineDash([2, 4]);
  ctx.font = "10.5px 'SF Mono', 'Cascadia Code', 'JetBrains Mono', Consolas, monospace";
  ctx.textAlign = "right";
  for (let i = 0; i <= 4; i++) {
    const y = pad.top + (ch / 4) * i;
    ctx.beginPath(); ctx.moveTo(pad.left, y); ctx.lineTo(pad.left + cw, y); ctx.stroke();
    const val = dMax - (yRange / 4) * i;
    ctx.fillStyle = labelColor;
    const fmt = series[0] && series[0].fmt;
    ctx.fillText(fmt ? fmt(val) : val.toFixed(1), pad.left - 6, y + 3.5);
  }
  ctx.setLineDash([]);

  // X axis labels (edge ticks inset so they are not clipped by overflow:hidden)
  if (n >= 1) {
    const firstTs = axisT0, span = axisT1 - axisT0;
    ctx.fillStyle = labelColor;
    ctx.font = "10.5px 'SF Mono', 'Cascadia Code', 'JetBrains Mono', Consolas, monospace";
    for (let i = 0; i <= 4; i++) {
      const x = pad.left + (cw / 4) * i;
      const d = new Date((firstTs + (span / 4) * i) * 1000);
      const lab = formatChartXLabel(d, span, firstTs, axisT1);
      ctx.textAlign = i === 0 ? "left" : (i === 4 ? "right" : "center");
      ctx.fillText(lab, x, h - 6);
    }
  }

  // Series clipped strictly to the plot rect — peaks cannot paint into legend/title.
  // Multi-series (load1/5/15, DNS/TCP/…): never area-fill + never Catmull-Rom smooth.
  // Dense 1h/3h samples make gauges nearly coincide; fills/smoothing stack into
  // "1～2 条曲线" 闪烁假象。单序列仍保留面积与轻平滑。
  ctx.save();
  ctx.beginPath();
  ctx.rect(pad.left, pad.top, cw, ch);
  ctx.clip();
  const histSeriesN = series.filter(s => !s.dashed && s.kind !== "forecast"
    && s.kind !== "compare_pop" && s.kind !== "compare_yoy" && !s.compare).length;
  const multiHist = histSeriesN > 1;
  const built = series.map((s, sIdx) => {
    const pts = [];
    vis.forEach((sm, i) => {
      const v = seriesVal(s, sm);
      if (v !== null) pts.push({ x: xAt(i), y: yAt(v), val: v });
    });
    return { s, sIdx, pts };
  });
  // Pass 1: area fill only for single history series (forecast/compare never fill).
  if (!multiHist) {
    built.forEach(({ s, pts }) => {
      if (pts.length < 2) return;
      if (s.dashed || s.kind === "forecast" || s.kind === "compare_pop" || s.kind === "compare_yoy" || s.compare) return;
      const wantSmooth = pts.length > 12;
      const grad = ctx.createLinearGradient(0, pad.top, 0, pad.top + ch);
      grad.addColorStop(0, s.color + "35");
      grad.addColorStop(0.4, s.color + "15");
      grad.addColorStop(0.7, s.color + "06");
      grad.addColorStop(1, s.color + "01");
      ctx.fillStyle = grad;
      const baseY = pad.top + ch;
      ctx.beginPath();
      seriesPathCommands(ctx, pts, wantSmooth);
      ctx.lineTo(pts[pts.length - 1].x, baseY);
      ctx.lineTo(pts[0].x, baseY);
      ctx.closePath();
      ctx.fill();
    });
  }
  // Pass 2: strokes on top so every series stays visible when values nearly overlap.
  built.forEach(({ s, sIdx, pts }) => {
    if (pts.length < 2) return;
    ctx.save();
    ctx.strokeStyle = s.color;
    // Stagger widths so nearly-identical gauges (load1≈load5≈load15) remain separable.
    ctx.lineWidth = multiHist ? Math.max(1.4, 2.4 - sIdx * 0.35) : (sIdx === 0 ? 2.2 : 1.8);
    ctx.lineJoin = "round"; ctx.lineCap = "round";
    if (s.dashed || s.kind === "forecast") ctx.setLineDash([6, 4]);
    else if (s.kind === "compare_pop" || s.kind === "compare_yoy" || s.compare) ctx.setLineDash([2, 3]);
    else if (multiHist && sIdx > 0 && sIdx % 2 === 1) ctx.setLineDash([10, 3]); // alternate slight dash
    else ctx.setLineDash([]);
    // Dense short windows: polyline only — smooth pulls coincident gauges into one ribbon.
    const wantSmooth = !multiHist && pts.length > 12 && pts.length <= 240
      && !s.dashed && s.kind !== "forecast"
      && s.kind !== "compare_pop" && s.kind !== "compare_yoy" && !s.compare;
    ctx.beginPath();
    seriesPathCommands(ctx, pts, wantSmooth);
    ctx.stroke();
    ctx.setLineDash([]);
    ctx.restore();
  });

  // Realtime | forecast boundary (left=历史, right=预测)，中轴居中
  if (state.nowTs && n >= 2 && axisT1 > axisT0) {
    const nowTs = +state.nowTs;
    if (nowTs >= axisT0 && nowTs <= axisT1) {
      const nx = pad.left + ((nowTs - axisT0) / (axisT1 - axisT0)) * cw;
      ctx.fillStyle = "rgba(34,197,94,0.04)";
      ctx.fillRect(pad.left, pad.top, Math.max(0, nx - pad.left), ch);
      ctx.fillStyle = "rgba(99,102,241,0.07)";
      ctx.fillRect(nx, pad.top, Math.max(0, pad.left + cw - nx), ch);
      ctx.strokeStyle = "rgba(239,68,68,0.9)";
      ctx.lineWidth = 1.5;
      ctx.setLineDash([]);
      ctx.beginPath(); ctx.moveTo(nx, pad.top); ctx.lineTo(nx, pad.top + ch); ctx.stroke();
      ctx.fillStyle = txtColor;
      ctx.font = "600 10px -apple-system, 'Segoe UI', sans-serif";
      ctx.textAlign = "left";
      ctx.fillText("现在", nx + 4, pad.top + 12);
    }
  }

  // Box-select + crosshair inside clip
  if (state.drag && state.moved && state.downX !== null && state.curX !== null) {
    const x0 = Math.min(state.downX, state.curX), x1 = Math.max(state.downX, state.curX);
    ctx.fillStyle = "rgba(76,141,255,.12)"; ctx.fillRect(x0, pad.top, x1 - x0, ch);
    ctx.strokeStyle = "rgba(76,141,255,.5)"; ctx.lineWidth = 1; ctx.setLineDash([4, 4]);
    ctx.strokeRect(x0, pad.top, x1 - x0, ch); ctx.setLineDash([]);
  }
  if (state.hover >= state.i0 && state.hover <= state.i1 && !state.drag) {
    const li = state.hover - state.i0, x = xAt(li);
    ctx.strokeStyle = "rgba(200,210,230,.22)"; ctx.lineWidth = 0.8;
    ctx.setLineDash([3, 5]);
    ctx.beginPath(); ctx.moveTo(x, pad.top); ctx.lineTo(x, pad.top + ch); ctx.stroke();
    ctx.setLineDash([]);
    series.forEach(s => {
      const v = seriesVal(s, vis[li]); if (v === null) return;
      const py = yAt(v);
      ctx.fillStyle = s.color + "25"; ctx.beginPath(); ctx.arc(x, py, 8, 0, Math.PI * 2); ctx.fill();
      ctx.fillStyle = s.color; ctx.beginPath(); ctx.arc(x, py, 3.5, 0, Math.PI * 2); ctx.fill();
      ctx.strokeStyle = "#fff"; ctx.lineWidth = 1.5;
      ctx.beginPath(); ctx.arc(x, py, 3.5, 0, Math.PI * 2); ctx.stroke();
    });
  }
  ctx.restore();
}

// attachChartEvents wires pointer interaction once per canvas element; handlers
// read the live state from canvas._chart so a persistent canvas (the zoom modal)
// never accumulates duplicate listeners.
function attachChartEvents(canvas) {
  if (canvas._evt) return;
  canvas._evt = true;
  // Map a pointer's clientX into the chart's CSS-pixel coordinate space (state.W),
  // which is what drawChart / pad.left / _cw work in. Using canvas.width (the
  // dpr-scaled backing buffer) here caused the crosshair to be offset by the
  // devicePixelRatio on HiDPI / zoomed displays — hovering snapped to the wrong point.
  const toX = e => {
    const st = canvas._chart;
    const r = canvas.getBoundingClientRect();
    if (!r.width) return 0;
    const W = (st && st.W) || r.width; // CSS-pixel width the chart was drawn with
    return (e.clientX - r.left) * (W / r.width);
  };
  const localIdx = (st, x) => {
    const n = st._n; if (n <= 1) return 0;
    // 预测居中模式下按时间轴命中最近点
    if (st._axisT1 > st._axisT0 && st._cw > 0) {
      const ts = st._axisT0 + ((x - st.pad.left) / st._cw) * (st._axisT1 - st._axisT0);
      const vis = st.all.slice(st.i0, st.i1 + 1);
      let best = 0, bestD = Infinity;
      for (let i = 0; i < vis.length; i++) {
        const d = Math.abs((vis[i].timestamp || 0) - ts);
        if (d < bestD) { bestD = d; best = i; }
      }
      return best;
    }
    return Math.max(0, Math.min(n - 1, Math.round((x - st.pad.left) / st._cw * (n - 1))));
  };
  canvas.addEventListener("mousemove", e => {
    const st = canvas._chart; if (!st) return;
    const x = toX(e);
    if (st.drag) { st.curX = x; if (Math.abs(x - st.downX) > 4) st.moved = true; }
    const li = localIdx(st, x); st.hover = st.i0 + li;
    drawChart(st); showChartTip(st, e, li);
  });
  canvas.addEventListener("mousedown", e => { const st = canvas._chart; if (!st) return; st.drag = true; st.downX = toX(e); st.curX = st.downX; st.moved = false; });
  canvas.addEventListener("mouseup", e => {
    const st = canvas._chart; if (!st) return;
    if (st.drag && st.moved) {
      const a = localIdx(st, st.downX), b = localIdx(st, toX(e));
      const lo = Math.min(a, b), hi = Math.max(a, b);
      if (hi - lo >= 1) { const base = st.i0; st.i1 = base + hi; st.i0 = base + lo; }
    } else if (st.drag && !st.moved && !st.isZoom) { openChartZoom(st); }
    st.drag = false; st.downX = st.curX = null; st.moved = false; drawChart(st);
  });
  canvas.addEventListener("mouseleave", () => { const st = canvas._chart; if (!st) return; st.hover = -1; st.drag = false; st.moved = false; hideChartTip(); drawChart(st); });
  canvas.addEventListener("dblclick", () => { const st = canvas._chart; if (!st) return; st.i0 = 0; st.i1 = st.all.length - 1; st.hover = -1; hideChartTip(); drawChart(st); });
}

function showChartTip(state, e, li) {
  const vis = state.all.slice(state.i0, state.i1 + 1);
  const sm = vis[li]; if (!sm) { hideChartTip(); return; }
  const d = new Date(sm.timestamp * 1000);
  const time = `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")} ${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
  const nowTs = +state.nowTs || 0;
  const inFuture = !!(nowTs && sm.timestamp > nowTs + 1);
  let rows = "";
  state.series.forEach(s => {
    const v = seriesVal(s, sm);
    const isFc = s.kind === "forecast" || s.dashed || String(s.key || "").indexOf("fc_") === 0;
    // 未来区不展示历史序列的空值；历史区不展示预测空值；避免整列 "—"
    if (v === null) {
      if (inFuture && !isFc) return;
      if (!inFuture && isFc) return;
      return;
    }
    const txt = s.fmt ? s.fmt(v) : v.toFixed(1);
    rows += `<div class="tip-r"><span class="tip-dot" style="background:${s.color}"></span><span>${esc(s.label)}</span><span class="tip-v">${esc(txt)}</span></div>`;
  });
  if (!rows) { hideChartTip(); return; }
  const t = chartTipEl();
  t.innerHTML = `<div class="tip-t">${time}</div>${rows}`;
  t.style.display = "block";
  const tipW = t.offsetWidth || 180, tipH = t.offsetHeight || 80;
  let px = e.clientX + 14, py = e.clientY + 14;
  if (px + tipW > window.innerWidth - 8) px = e.clientX - tipW - 14;
  if (py + tipH > window.innerHeight - 8) py = e.clientY - tipH - 14;
  if (px < 8) px = 8;
  if (py < 8) py = 8;
  t.style.left = px + "px"; t.style.top = py + "px";
}

// openChartZoom opens the enlarge modal, re-rendering the source chart on a
// larger canvas that keeps the source's current visible window and stays fully
// interactive (hover / box-zoom / dbl-click reset).
let ZOOM_CHART_SRC = null;
/** Reload context for zoom time-range switching (host / check / AI chart). */
let ZOOM_CTX = null; // { hostId, checkId, checkType, checkName, apiBase, mode, metrics, series, yMin, yMax, titleBase, forecastScope, rangeH, custom, canReload }

function zoomMetricField(m) {
  switch (String(m || "").toLowerCase()) {
    case "cpu": return "cpu_percent";
    case "memory": case "mem": return "mem_percent";
    case "disk": return "disk_percent";
    case "load": return "load1";
    case "network": case "net": return "net_rx_mbps";
    case "io": return "disk_read_mbps";
    default: return String(m || "");
  }
}

function estimateZoomRangeHours(src) {
  const base = src && (src._fcBase || src._aiBase);
  const samples = (base && base.samples) || (src && src.all) || [];
  if (samples.length >= 2) {
    const a = +(samples[0].timestamp || samples[0].ts || 0);
    const b = +(samples[samples.length - 1].timestamp || samples[samples.length - 1].ts || 0);
    const h = (b - a) / 3600;
    if (h > 0.2) {
      // snap to nearest preset
      let best = CHART_SPANS[0], bestD = Math.abs(h - best);
      for (const s of CHART_SPANS) {
        const d = Math.abs(h - s);
        if (d < bestD) { best = s; bestD = d; }
      }
      return best;
    }
  }
  if (typeof DETAIL_TIME_RANGE === "number" && DETAIL_TIME_RANGE > 0) return DETAIL_TIME_RANGE;
  if (typeof CHK_HIST !== "undefined" && CHK_HIST && typeof CHK_HIST.range === "number" && CHK_HIST.range > 0 && !CHK_HIST.custom) {
    return CHK_HIST.range;
  }
  return 6;
}

function buildZoomCtxFromSrc(src) {
  const base = src && (src._fcBase || src._aiBase) || {};
  // 阈值线（kind:'threshold'）要留下：放大预览里同样需要"离触发还有多远"。其余 dashed
  // 序列是预测线，重载时会重新算，留着只会画两遍。
  const series = (base.series || src.series || []).filter(s => s && s.kind !== "forecast" && (!s.dashed || s.kind === "threshold"));
  const reload = base.reload || src.reload || null;
  const hostId = (reload && reload.hostId) || (src.forecastScope === "host-detail" ? DETAIL_HOST_ID : "") || "";
  const checkId = (reload && (reload.checkId || reload.id)) || "";
  const mode = (reload && reload.mode) || (hostId && series.some(s => /_percent$|^load\d/.test(String(s.key || ""))) ? "fields" : (reload ? reload.mode : ""));
  const canReload = !!(hostId || (reload && reload.hostId) || checkId || (reload && typeof reload.fetch === "function"));
  return {
    hostId: hostId || (reload && reload.hostId) || "",
    checkId: checkId || "",
    checkType: (reload && (reload.checkType || reload.type)) || "",
    checkName: (reload && (reload.checkName || reload.name)) || "",
    apiBase: (reload && reload.base) || "checks",
    mode: mode || (reload && reload.metrics ? "ai-mapped" : (hostId ? "fields" : (checkId ? "check" : ""))),
    metrics: (reload && reload.metrics) || [],
    series,
    yMin: base.yMin != null ? base.yMin : src.yMin,
    yMax: base.yMax != null ? base.yMax : src.yMax,
    titleBase: String((base.title || src.title || "").replace(/\s*[·•]\s*放大预览\s*$/, "")),
    forecastScope: src.forecastScope || (reload && reload.forecastScope) || "",
    rangeH: estimateZoomRangeHours(src),
    custom: (typeof CHK_HIST !== "undefined" && CHK_HIST && CHK_HIST.custom && checkId && CHK_HIST.id === checkId) ? CHK_HIST.custom : null,
    canReload
  };
}

function renderZoomRangeControls() {
  const box = $("chartZoomRanges");
  if (!box) return;
  if (!ZOOM_CTX) { box.innerHTML = ""; return; }
  const rangeH = ZOOM_CTX.custom ? -1 : ZOOM_CTX.rangeH;
  const can = ZOOM_CTX.canReload;
  box.innerHTML = `
    ${can ? renderChartControls(rangeH, "zoom-range") : `<span class="hint">${I18N.t("ui.zoom_range_local", "当前图仅支持框选缩放（无主机历史可重载）")}</span>`}
    ${can ? `<button type="button" class="chip-btn ${ZOOM_CTX.custom ? "active" : ""}" data-zoom-custom-toggle title="${I18N.t("time.custom_range", "自定义时间范围")}">${I18N.t("time.custom", "自定义")}</button>` : ""}
  `;
  const panel = $("chartZoomCustomPanel");
  if (panel) {
    panel.hidden = !(ZOOM_CTX.custom || (panel.dataset.forceOpen === "1"));
    if (ZOOM_CTX.custom) {
      const f = $("chartZoomCustomFrom"), t = $("chartZoomCustomTo");
      if (f) f.value = toLocalDatetimeValue(ZOOM_CTX.custom.from);
      if (t) t.value = toLocalDatetimeValue(ZOOM_CTX.custom.to);
    }
  }
}

function mapHostSamplesForZoom(rawSamples, ctx) {
  const samples = Array.isArray(rawSamples) ? rawSamples : [];
  if (!ctx || ctx.mode !== "ai-mapped" || !ctx.metrics || !ctx.metrics.length) {
    return samples;
  }
  const metrics = ctx.metrics;
  return samples.map(sm => {
    const row = { timestamp: sm.timestamp || sm.ts };
    metrics.forEach((m, i) => {
      const field = zoomMetricField(m);
      let v = sm[field];
      if (v == null && m === "load") v = sm.load1;
      if (v == null || !isFinite(+v)) return;
      row["s" + i] = +v;
    });
    return row;
  });
}

async function fetchZoomHostSamples(hostId, from, to) {
  const r = await fetch(`${API}/hosts/${encodeURIComponent(hostId)}/history?from=${from}&to=${to}`, { credentials: "same-origin" });
  if (!r.ok) throw new Error("历史拉取失败 HTTP " + r.status);
  const j = await r.json();
  const raw = Array.isArray(j) ? j : (Array.isArray(j.samples) ? j.samples : []);
  return typeof alignHistoryGaugeSamples === "function" ? alignHistoryGaugeSamples(raw) : raw;
}

async function fetchZoomCheckSamples(checkId, from, to, apiBase) {
  const sinceMin = Math.max(1, Math.ceil((to - from) / 60));
  const qs = new URLSearchParams({ since_min: String(sinceMin), from: String(from), to: String(to) });
  const base = apiBase || "checks";
  const r = await fetch(`${API}/${base}/${encodeURIComponent(checkId)}/history?${qs}`, { credentials: "same-origin" });
  if (!r.ok) throw new Error("拨测历史拉取失败 HTTP " + r.status);
  const all = await r.json().catch(() => []);
  const pts = (Array.isArray(all) ? all : []).filter(p => {
    const ts = +(p.timestamp || p.ts || 0);
    return ts >= from && ts <= to;
  });
  return pts.map(p => ({
    timestamp: p.timestamp || p.ts,
    latency_ms: p.latency_ms,
    loss_pct: (typeof p.loss_pct === "number" ? p.loss_pct : null),
    ok: p.ok
  }));
}

function resolveZoomWindow() {
  if (!ZOOM_CTX) return null;
  if (ZOOM_CTX.custom) return { from: ZOOM_CTX.custom.from, to: ZOOM_CTX.custom.to };
  const rangeH = ZOOM_CTX.rangeH || 6;
  const spanSec = Math.max(3600, rangeH * 3600);
  const step = chartStepForSpan(spanSec);
  const now = Math.floor(Date.now() / 1000);
  const to = typeof alignUnixFloor === "function" ? alignUnixFloor(now, step) : now;
  return { from: to - spanSec, to };
}

function zoomTitleWithRange(base, from, to) {
  const hours = Math.max(0.1, (to - from) / 3600);
  const label = hours < 24
    ? (`近 ${Math.round(hours * 10) / 10} 小时`)
    : (`近 ${Math.round(hours / 24 * 10) / 10} 天`);
  const clean = String(base || I18N.t("ui.trend", "趋势")).replace(/\s*[（(]近[^）)]*[）)]\s*/g, " ").replace(/\s+/g, " ").trim();
  return `${clean}（${label}） · ${I18N.t("ui.zoom_preview", "放大预览")}`;
}

function syncZoomRangeToCheckHist() {
  if (!ZOOM_CTX || !ZOOM_CTX.checkId || typeof CHK_HIST === "undefined" || !CHK_HIST) return;
  if (CHK_HIST.id !== ZOOM_CTX.checkId) return;
  if (ZOOM_CTX.custom) {
    CHK_HIST.custom = { from: ZOOM_CTX.custom.from, to: ZOOM_CTX.custom.to };
  } else {
    CHK_HIST.custom = null;
    CHK_HIST.range = ZOOM_CTX.rangeH || CHK_HIST.range || 1;
  }
  // 放大预览改时间后，同步底层历史弹窗（若仍打开），避免关闭后看到旧区间
  const mask = typeof $ === "function" ? $("checkHistMask") : null;
  if (mask && mask.classList.contains("show") && typeof loadCheckHistory === "function") {
    clearTimeout(syncZoomRangeToCheckHist._t);
    syncZoomRangeToCheckHist._t = setTimeout(() => {
      try { loadCheckHistory(); } catch (_) {}
    }, 80);
  }
}

async function reloadZoomChartData() {
  if (!ZOOM_CTX || !ZOOM_CTX.canReload) {
    await refreshChartZoomFromSrc();
    return;
  }
  const win = resolveZoomWindow();
  if (!win) return;
  const wrap = $("chartZoomCanvas") && $("chartZoomCanvas").closest(".chart-wrap");
  if (wrap) wrap.classList.add("is-loading");
  try {
    let samples = [];
    let reloadMeta = {
      forecastScope: ZOOM_CTX.forecastScope
    };
    if (ZOOM_CTX.checkId) {
      samples = await fetchZoomCheckSamples(ZOOM_CTX.checkId, win.from, win.to, ZOOM_CTX.apiBase);
      reloadMeta = {
        checkId: ZOOM_CTX.checkId,
        checkType: ZOOM_CTX.checkType,
        checkName: ZOOM_CTX.checkName,
        base: ZOOM_CTX.apiBase || "checks",
        mode: "check",
        forecastScope: ZOOM_CTX.forecastScope || "checks"
      };
      syncZoomRangeToCheckHist();
    } else if (ZOOM_CTX.hostId) {
      const raw = await fetchZoomHostSamples(ZOOM_CTX.hostId, win.from, win.to);
      samples = mapHostSamplesForZoom(raw, ZOOM_CTX);
      reloadMeta = {
        hostId: ZOOM_CTX.hostId,
        mode: ZOOM_CTX.mode,
        metrics: ZOOM_CTX.metrics,
        forecastScope: ZOOM_CTX.forecastScope
      };
    } else {
      await refreshChartZoomFromSrc();
      return;
    }
    if (!samples.length) {
      if (typeof toast === "function") toast(I18N.t("empty.no_history", "暂无历史数据"), "err");
      $("chartZoomTitle").textContent = zoomTitleWithRange(ZOOM_CTX.titleBase || "", win.from, win.to);
      renderZoomRangeControls();
      const z = createChart("chartZoomCanvas", [], [], ZOOM_CTX.yMin, ZOOM_CTX.yMax, {
        title: ZOOM_CTX.titleBase || "", isZoom: true
      });
      DETAIL_CHARTS.__zoom = z;
      return;
    }
    // 阈值线是常量，重载数据与它无关：原样保留（否则会被改成实线并参与预测）。
    const series = (ZOOM_CTX.series || []).map(s => s && s.kind === "threshold"
      ? Object.assign({}, s)
      : Object.assign({}, s, { kind: "history", dashed: false }));
    const horizonSec = Math.max(1800, win.to - win.from);
    const titleBase = ZOOM_CTX.titleBase || "";
    const title = zoomTitleWithRange(titleBase, win.from, win.to).replace(/\s*[·•]\s*放大预览\s*$/, "");
    const base = {
      samples, series,
      yMin: ZOOM_CTX.yMin, yMax: ZOOM_CTX.yMax,
      title, horizonSec,
      reload: reloadMeta
    };
    ZOOM_CHART_SRC = {
      all: samples, series, yMin: ZOOM_CTX.yMin, yMax: ZOOM_CTX.yMax,
      title, nowTs: 0, forecastScope: ZOOM_CTX.forecastScope,
      _fcBase: base, _aiBase: base, reload: base.reload
    };
    $("chartZoomTitle").textContent = zoomTitleWithRange(titleBase, win.from, win.to);
    renderZoomRangeControls();
    await refreshChartZoomFromSrc();
  } catch (e) {
    if (typeof toast === "function") toast(String(e.message || e), "err");
  } finally {
    if (wrap) wrap.classList.remove("is-loading");
  }
}

async function refreshChartZoomFromSrc() {
  const src = ZOOM_CHART_SRC;
  if (!src || !$("chartZoomMask") || !$("chartZoomMask").classList.contains("show")) return;
  const scope = src.forecastScope || (ZOOM_CTX && ZOOM_CTX.forecastScope) || "";
  const fcOn = scope && typeof isChartForecastOn === "function" && isChartForecastOn(scope);
  const base = src._fcBase || src._aiBase || null;
  const samples = (base && base.samples) || src.all;
  let series = (base && base.series) || src.series;
  // 放大预览只用历史序列做 enrich，避免把已有虚线再喂一遍
  series = (series || []).filter(s => s && s.kind !== "forecast" && !s.dashed);
  const yMin = base && base.yMin != null ? base.yMin : src.yMin;
  const yMax = base && base.yMax != null ? base.yMax : src.yMax;
  const title = src.title || "";
  let horizonSec = (base && base.horizonSec) || 0;
  if (!horizonSec && samples && samples.length >= 2) {
    const a = samples[0].timestamp || samples[0].ts || 0;
    const b = samples[samples.length - 1].timestamp || samples[samples.length - 1].ts || 0;
    horizonSec = Math.max(0, Math.round(+b - +a));
  }
  if (fcOn && horizonSec > 0 && horizonSec < 1800) horizonSec = 1800;
  let sm = samples, ser = series, nowTs = 0;
  if (fcOn && typeof enrichSamplesWithForecast === "function" && samples && samples.length >= 4) {
    const en = await enrichSamplesWithForecast(samples, series, {
      forecast: true,
      horizonSec,
      method: typeof getChartForecastModel === "function" ? getChartForecastModel(scope) : "auto",
      forecastScope: scope || ""
    });
    if (en && !en.stale) {
      const sliced = typeof sliceForecastForChart === "function"
        ? sliceForecastForChart(en, series, samples) : en;
      if (sliced && sliced.samples && sliced.samples.length) {
        sm = sliced.samples; ser = sliced.series; nowTs = sliced.nowTs || 0;
      } else if (en.samples) {
        sm = en.samples; ser = en.series; nowTs = en.nowTs || 0;
      }
    }
  } else if (!fcOn) {
    ser = series;
    nowTs = 0;
  }
  const z = createChart("chartZoomCanvas", sm, ser, yMin, yMax, {
    title, isZoom: true, nowTs, forecastScope: scope,
    axisFrom: src.axisFrom || 0, axisTo: src.axisTo || 0,
    _fcBase: base || { samples, series, yMin, yMax, title, horizonSec, reload: src.reload || (base && base.reload) }
  });
  if (z) {
    z.i0 = 0;
    z.i1 = (z.all ? z.all.length : 1) - 1;
    z.reload = src.reload || (base && base.reload) || null;
    drawChart(z);
    DETAIL_CHARTS.__zoom = z;
    ZOOM_CHART_SRC = z;
  }
}
function openChartZoom(src) {
  hideChartTip();
  ZOOM_CHART_SRC = src;
  ZOOM_CTX = buildZoomCtxFromSrc(src);
  $("chartZoomTitle").textContent = (src.title || I18N.t("ui.trend")) + " · " + I18N.t("ui.zoom_preview");
  const tools = $("chartZoomTools");
  if (tools) {
    const scope = (ZOOM_CTX && ZOOM_CTX.forecastScope) || src.forecastScope || "";
    const fc = (scope && typeof forecastChipHTML === "function") ? forecastChipHTML(scope) : "";
    const ai = `<button type="button" class="chip-btn ai-assist-btn" data-zoom-ai title="${I18N.t("hosts.ai_analyze_title", "用 AI 解读当前趋势图")}"><span class="ai-assist-btn-ic"><svg class=ico aria-hidden=true><use href=#i-bot></use></svg></span>${I18N.t("hosts.ai_analyze", "AI 分析")}</button>`;
    tools.innerHTML = fc + ai;
  }
  renderZoomRangeControls();
  const panel = $("chartZoomCustomPanel");
  if (panel) { panel.hidden = true; panel.dataset.forceOpen = ""; }
  $("chartZoomMask").classList.add("show");
  const scope = (ZOOM_CTX && ZOOM_CTX.forecastScope) || src.forecastScope || "";
  const fcOn = scope && typeof isChartForecastOn === "function" && isChartForecastOn(scope);
  // 可重载时按当前时间窗拉一次，保证与所选范围一致；否则直接画源图
  if (ZOOM_CTX && ZOOM_CTX.canReload) {
    reloadZoomChartData().catch(() => refreshChartZoomFromSrc());
    return;
  }
  if (fcOn) {
    refreshChartZoomFromSrc().catch(() => {
      const z = createChart("chartZoomCanvas", src.all, src.series, src.yMin, src.yMax, {
        title: src.title, isZoom: true, nowTs: src.nowTs || 0,
        forecastScope: scope,
        _fcBase: src._fcBase || src._aiBase || null
      });
      if (z) { z.i0 = 0; z.i1 = (z.all ? z.all.length : 1) - 1; drawChart(z); }
      DETAIL_CHARTS.__zoom = z;
    });
    return;
  }
  const histSeries = (src.series || []).filter(s => s && s.kind !== "forecast" && !s.dashed);
  const base = src._fcBase || src._aiBase;
  const samples = (base && base.samples) || src.all;
  const z = createChart("chartZoomCanvas", samples, histSeries.length ? histSeries : src.series, src.yMin, src.yMax, {
    title: src.title, isZoom: true, nowTs: 0,
    forecastScope: scope,
    axisFrom: src.axisFrom || 0, axisTo: src.axisTo || 0,
    _fcBase: base || null
  });
  if (z) { z.i0 = 0; z.i1 = (z.all ? z.all.length : 1) - 1; drawChart(z); }
  DETAIL_CHARTS.__zoom = z;
}

function analyzeZoomChartAI() {
  if (typeof openAIAssist !== "function") {
    if (typeof toast === "function") toast(I18N.t("assist.unavailable", "AI 面板未就绪"), "err");
    return;
  }
  const src = ZOOM_CHART_SRC;
  if (!src) {
    if (typeof toast === "function") toast(I18N.t("empty.no_history", "暂无历史数据"), "err");
    return;
  }
  const base = src._fcBase || src._aiBase || {};
  const samples = ((base.samples || src.all) || []).filter(Boolean);
  const series = ((ZOOM_CTX && ZOOM_CTX.series) || base.series || src.series || [])
    .filter(s => s && s.kind !== "forecast" && !s.dashed);
  if (!samples.length || !series.length) {
    if (typeof toast === "function") toast(I18N.t("empty.no_history", "暂无历史数据"), "err");
    return;
  }
  const first = samples[0], last = samples[samples.length - 1];
  const t0 = +(first.timestamp || first.ts || 0);
  const t1 = +(last.timestamp || last.ts || 0);
  const title = (ZOOM_CTX && ZOOM_CTX.titleBase) || src.title || I18N.t("ui.trend", "趋势");
  const lines = [
    `图表：${title}`,
    ZOOM_CTX && ZOOM_CTX.checkId ? `拨测：${ZOOM_CTX.checkName || ZOOM_CTX.checkId}（id=${ZOOM_CTX.checkId}，类型=${ZOOM_CTX.checkType || "?"}）` : "",
    ZOOM_CTX && ZOOM_CTX.hostId ? `主机：${(typeof HostPicker !== "undefined" && HostPicker.displayHost) ? HostPicker.displayHost(ZOOM_CTX.hostId) : (ZOOM_CTX.titleBase || "未知主机")}` : "",
    `样本数：${samples.length}，时间跨度：约 ${((t1 - t0) / 3600).toFixed(2)} 小时（${t0 ? new Date(t0 * 1000).toLocaleString() : "?"} → ${t1 ? new Date(t1 * 1000).toLocaleString() : "?"}）`,
  ].filter(Boolean);
  series.forEach(s => {
    const key = s.key;
    let sum = 0, n = 0, peak = -Infinity, cur = null;
    samples.forEach(sm => {
      let v;
      try { v = typeof seriesVal === "function" ? seriesVal(s, sm) : sm[key]; } catch (_) { v = null; }
      if (v == null || !isFinite(+v)) return;
      v = +v;
      sum += v; n++;
      if (v > peak) peak = v;
      cur = v;
    });
    if (!n) {
      lines.push(`${s.label || key}：无有效采样`);
      return;
    }
    const fmt = typeof s.fmt === "function" ? s.fmt : (v => String(Math.round(v * 100) / 100));
    lines.push(`${s.label || key}：均值 ${fmt(sum / n)} · 峰值 ${fmt(peak)} · 当前 ${fmt(cur)}`);
  });
  if (ZOOM_CTX && ZOOM_CTX.checkId) {
    const okN = samples.filter(sm => sm.ok === true).length;
    if (samples.some(sm => typeof sm.ok === "boolean")) {
      lines.push(`可用率：${(okN / samples.length * 100).toFixed(1)}%（成功 ${okN}/${samples.length}）`);
    }
  }
  lines.push("", "请基于以上趋势做根因研判与处置建议；关注尖峰、突降、持续抬升与可用率变化。");
  openAIAssist({
    task: "chart_analysis",
    mode: "analyze",
    title: "AI · 趋势诊断 · " + title,
    context: lines.join("\n").slice(0, 12000),
    hint: "正在解读当前放大预览中的趋势…"
  });
}
document.addEventListener("chart-forecast-toggle", (ev) => {
  if (!ev.detail || !ZOOM_CHART_SRC) return;
  const scope = ZOOM_CHART_SRC.forecastScope || (ZOOM_CTX && ZOOM_CTX.forecastScope) || "";
  if (!scope || ev.detail.scope !== scope) return;
  const mask = $("chartZoomMask");
  if (!mask || !mask.classList.contains("show")) return;
  refreshChartZoomFromSrc().catch(() => {});
});

// Zoom modal: time-range chips + custom range + AI
safeAddEventListener("chartZoomMask", "click", (e) => {
  if (e.target.closest && e.target.closest("[data-zoom-ai]")) {
    e.preventDefault();
    e.stopPropagation();
    analyzeZoomChartAI();
    return;
  }
  if (!ZOOM_CTX) return;
  const rangeBtn = e.target.closest && e.target.closest("[data-zoom-range]");
  if (rangeBtn) {
    e.preventDefault();
    e.stopPropagation();
    const h = parseInt(rangeBtn.getAttribute("data-zoom-range"), 10);
    if (!Number.isFinite(h) || h <= 0) return;
    ZOOM_CTX.custom = null;
    ZOOM_CTX.rangeH = h;
    const panel = $("chartZoomCustomPanel");
    if (panel) { panel.hidden = true; panel.dataset.forceOpen = ""; }
    renderZoomRangeControls();
    reloadZoomChartData();
    return;
  }
  const tog = e.target.closest && e.target.closest("[data-zoom-custom-toggle]");
  if (tog) {
    e.preventDefault();
    e.stopPropagation();
    const panel = $("chartZoomCustomPanel");
    if (!panel) return;
    const open = panel.hidden;
    panel.hidden = !open;
    panel.dataset.forceOpen = open ? "1" : "";
    if (open) {
      const win = resolveZoomWindow() || { from: Math.floor(Date.now() / 1000) - 3600, to: Math.floor(Date.now() / 1000) };
      const f = $("chartZoomCustomFrom"), t = $("chartZoomCustomTo");
      if (f) f.value = toLocalDatetimeValue(win.from);
      if (t) t.value = toLocalDatetimeValue(win.to);
      if (f) f.focus();
    }
    return;
  }
});
safeAddEventListener("chartZoomCustomApply", "click", (e) => {
  e.preventDefault();
  e.stopPropagation();
  if (!ZOOM_CTX) return;
  applyCustomRangeFromInputs($("chartZoomCustomFrom"), $("chartZoomCustomTo"), (from, to) => {
    ZOOM_CTX.custom = { from, to };
    ZOOM_CTX.rangeH = Math.max(1, Math.round((to - from) / 3600));
    renderZoomRangeControls();
    reloadZoomChartData();
  });
});
function sparkBlock(title, series, color) {
  const last = series.length ? series[series.length - 1] : 0;
  return `<div class="field"><label>${title} · 当前 ${(last || 0).toFixed(1)}</label>
    <div class="spark">${sparkline(series, color)}</div></div>`;
}
function sparkline(series, color) {
  const w = 500, h = 46, n = series.length, max = 100;
  if (n < 2) return `<svg class="sparkline" viewBox="0 0 ${w} ${h}"></svg>`;
  const pts = series.map((v, i) => {
    const x = i / (n - 1) * w;
    const y = h - 2 - (Math.max(0, Math.min(v || 0, max)) / max) * (h - 4);
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  }).join(" ");
  const gid = "g" + Math.random().toString(36).slice(2, 7);
  return `<svg class="sparkline" viewBox="0 0 ${w} ${h}" preserveAspectRatio="none">
    <defs><linearGradient id="${gid}" x1="0" x2="0" y1="0" y2="1">
      <stop offset="0" stop-color="${color}" stop-opacity=".35"/><stop offset="1" stop-color="${color}" stop-opacity="0"/>
    </linearGradient></defs>
    <polygon points="0,${h} ${pts} ${w},${h}" fill="url(#${gid})"/>
    <polyline points="${pts}" fill="none" stroke="${color}" stroke-width="1.6"/></svg>`;
}
