/*
 * WxTap Core cloud audit hook.
 *
 * Captures wx.cloud method traffic (callFunction/storage/container and other
 * methods), database proxy calls (collection add/get/update/remove/count,
 * doc, where, aggregate), direct wx.cloud hooks, and WeixinJSBridge
 * operateWXData/operateCloudFunction. Also provides manual-call and
 * static-scan helpers. Records go into a bounded, sequence-numbered buffer
 * drained via the seq+drain protocol (same shape as core/hooks/wxapi.js).
 *
 * Exposed API (invoked through CDP Runtime.evaluate):
 *   window.cloudAudit.install() (alias installHook)   -> {ok, totalHooked, ...}
 *   window.cloudAudit.uninstallHook()                 -> void
 *   window.cloudAudit.drain(afterSeq, limit, afterUpdateSeq, updateLimit)
 *                                                     -> {records:[{seq,record}], updates:[{seq,update}],
 *                                                         nextSeq, nextUpdateSeq, hasMore,
 *                                                         droppedRecords, droppedUpdates}
 *   window.cloudAudit.detectEnv() / callFunction(name, data) / scanCloudFunctions()
 *   window.cloudAudit.getHookedCalls() / clearHookedCalls() / getHookedApps()
 *   window.cloudAudit.getDiscoveredFunctions() / stopAutoHook()
 *
 * Two streams share this buffer, both shaped `{seq, <payload>}` (same protocol
 * as core/hooks/wxapi.js):
 *   - records: every call.
 *   - updates: the settled outcome frame of every record, so the shell and the
 *     database learn the final status and the call's duration.
 *
 * Overload is observable (R12): each stream tracks its unread sequence gaps.
 * drain() reports cumulative unread gaps as droppedRecords/droppedUpdates;
 * acknowledged entries aging out of retention are not data loss.
 */
(function() {
  var _global = typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : this);
  if (_global._wxtapCloudAuditReady) return;
  _global._wxtapCloudAuditReady = true;

  // Burst-absorption caps for the two page-side buffers (R13). The value bounds
  // how large a burst the page can hold while the shell is busy, and it is also
  // the page realm's worst-case memory.
  //
  // This value is mirrored on the shell side: desktop/internal/api/ipc/
  // hookfeeder.go's `deliveredCapacity` (the replay-dedup FIFO) *must* stay
  // larger than RECORD_BUFFER_CAPACITY + UPDATE_BUFFER_CAPACITY. After ResetAck
  // the drain re-reads both buffers from seq 0, and the FIFO is what filters
  // that replay. The names stay parseable - the shell parses these constants out
  // of this file instead of hardcoding a second copy (see core/hooks/wxapi.js).
  var RECORD_BUFFER_CAPACITY = 5000;
  var UPDATE_BUFFER_CAPACITY = 5000;
  var DEFAULT_UPDATE_LIMIT = 200;

  var drainState = {
    seq: 0,
    buffer: [],
    updateSeq: 0,
    updates: [],
    // Cumulative unread gaps, measured against acknowledged cursors on drain.
    droppedRecords: 0,
    droppedUpdates: 0,
    accountedSeq: 0,
    accountedUpdateSeq: 0
  };

  function pushRecord(record) {
    drainState.seq += 1;
    var seq = drainState.seq;
    // rid is the record's stable identity, derived exactly like
    // traffic_records.id (desktop/internal/cloud/drainer.go's Convert, which
    // prefers rid over recomputing it): "<type>-<appId>-<ts>-<seq>". It lets the
    // event stream and the poll path recognise the same capture.
    record.rid = record.type + '-' + (record.appId || '') + '-' + record.ts + '-' + seq;
    drainState.buffer.push({ seq: seq, record: record });
    while (drainState.buffer.length > RECORD_BUFFER_CAPACITY) {
      drainState.buffer.shift();
    }
    return seq;
  }

  function pushUpdate(record) {
    var settledAt = Date.now();
    var durationMs = settledAt - record.ts;
    if (!(durationMs >= 0)) durationMs = 0;
    // The update frame carries the outcome; the buffer entry wraps it the same
    // way the record buffer does ({seq, record}), so a consumer walks both
    // streams identically.
    var update = {
      rid: record.rid,
      status: record.status,
      durationMs: durationMs,
      settledAt: settledAt
    };
    // result and error are mutually exclusive on a settled call.
    if (record.error !== undefined) {
      update.error = record.error;
    } else if (record.result !== undefined) {
      update.result = record.result;
    }
    drainState.updateSeq += 1;
    drainState.updates.push({ seq: drainState.updateSeq, update: update });
    while (drainState.updates.length > UPDATE_BUFFER_CAPACITY) {
      drainState.updates.shift();
    }
  }

  function drainRecords(afterSeq, limit) {
    var floor = Math.max(afterSeq, drainState.accountedSeq);
    var evictedThrough = drainState.buffer.length ? drainState.buffer[0].seq - 1 : drainState.seq;
    if (evictedThrough > floor) drainState.droppedRecords += evictedThrough - floor;
    drainState.accountedSeq = Math.max(floor, evictedThrough);
    var out = [];
    var nextSeq = afterSeq;
    var hasMore = false;
    for (var i = 0; i < drainState.buffer.length; i++) {
      var entry = drainState.buffer[i];
      if (entry.seq <= afterSeq) continue;
      if (out.length >= limit) { hasMore = true; break; }
      out.push(entry);
      nextSeq = entry.seq;
    }
    return { records: out, nextSeq: nextSeq, hasMore: hasMore };
  }

  function drainUpdates(afterUpdateSeq, limit) {
    var out = [];
    var nextUpdateSeq = afterUpdateSeq;
    var hasMore = false;
    // limit 0 means "do not read the update stream" (the MCP tool predates it
    // and asks for records only). The cursor must stay put, otherwise those
    // updates would be silently skipped for a later caller that does want them.
    if (limit === 0) return { updates: out, nextUpdateSeq: nextUpdateSeq, hasMore: hasMore };
    var floor = Math.max(afterUpdateSeq, drainState.accountedUpdateSeq);
    var evictedThrough = drainState.updates.length ? drainState.updates[0].seq - 1 : drainState.updateSeq;
    if (evictedThrough > floor) drainState.droppedUpdates += evictedThrough - floor;
    drainState.accountedUpdateSeq = Math.max(floor, evictedThrough);
    for (var i = 0; i < drainState.updates.length; i++) {
      var entry = drainState.updates[i];
      if (entry.seq <= afterUpdateSeq) continue;
      if (out.length >= limit) { hasMore = true; break; }
      out.push(entry);
      nextUpdateSeq = entry.seq;
    }
    return { updates: out, nextUpdateSeq: nextUpdateSeq, hasMore: hasMore };
  }

  function findEntry(seq) {
    for (var i = drainState.buffer.length - 1; i >= 0; i--) {
      if (drainState.buffer[i].seq === seq) return drainState.buffer[i];
    }
    return null;
  }

  function settleBySeq(seq, status, result, error) {
    var entry = findEntry(seq);
    if (!entry) return; // already evicted; nothing to settle
    var r = entry.record;
    // A record settles once: a success callback landing next to a promise
    // resolution must not append a second update frame for the same rid.
    var changed = r.status !== status;
    if (result !== undefined) r.result = result;
    if (error !== undefined) r.error = error;
    r.status = status;
    if (changed) pushUpdate(r);
  }

  function settleIfPending(seq, status, result, error) {
    var entry = findEntry(seq);
    if (!entry || entry.record.status !== 'pending') return;
    settleBySeq(seq, status, result, error);
  }

  var cloudAudit = {
    _hookedClouds: [],   // [{cloud, appId, origMethods}]
    _proxiedDbs: [],     // [{db, origCol, wrappedCol}]
    _autoHookTimer: null,
    autoHookEnabled: false,
    _installGen: 0,

    _markHiddenFlag: function(obj, flag) {
      try {
        Object.defineProperty(obj, flag, { value: true, configurable: true, enumerable: false, writable: true });
      } catch (e) {
        try { obj[flag] = true; } catch (e2) {}
      }
    },

    // ── 扫描所有 frame，收集所有 wx.cloud 实例 ──
    _findAllFrames: function() {
      var frames = [];
      var seen = [];
      function tryAdd(w) {
        try {
          if (!w || !w.wx) return;
          for (var i = 0; i < seen.length; i++) { if (seen[i] === w) return; }
          seen.push(w);
          frames.push(w);
        } catch(e) {}
      }
      // In appservice context, try _global directly
      tryAdd(_global);
      var sources = [_global];
      try { if (_global.parent && _global.parent !== _global) sources.push(_global.parent); } catch(e) {}
      for (var s = 0; s < sources.length; s++) {
        try {
          var src = sources[s];
          if (src.frames) {
            for (var i = 0; i < src.frames.length; i++) {
              try { tryAdd(src.frames[i]); } catch(e) {}
            }
          }
        } catch(e) {}
      }
      return frames;
    },

    _getAppIdFromFrame: function(frame) {
      try {
        var cfg = frame.__wxConfig || {};
        if (cfg.accountInfo) {
          var ai = cfg.accountInfo;
          if (ai.appAccount && ai.appAccount.appId) return ai.appAccount.appId;
          if (ai.appId) return ai.appId;
        }
        if (cfg.appId) return cfg.appId;
        if (cfg.appid) return cfg.appid;
      } catch(e) {}
      try {
        var info = frame.wx && frame.wx.getAccountInfoSync && frame.wx.getAccountInfoSync();
        var miniProgram = info && info.miniProgram;
        if (miniProgram && miniProgram.appId) return miniProgram.appId;
      } catch(e) {}
      return '';
    },

    _getEnvFromFrame: function(frame) {
      try {
        var cfg = frame.__wxConfig || {};
        if (cfg.envList) return cfg.envList;
        if (cfg.cloud && cfg.cloud.env) return cfg.cloud.env;
        if (frame.wx.cloud && frame.wx.cloud._config) return frame.wx.cloud._config.env;
      } catch(e) {}
      return null;
    },

    // ── 环境探测 (返回所有发现的小程序) ──
    detectEnv: function() {
      var frames = this._findAllFrames();
      if (frames.length === 0) {
        return { ok: false, reason: 'no miniprogram frames found' };
      }
      var apps = [];
      for (var i = 0; i < frames.length; i++) {
        var f = frames[i];
        try {
          if (!f.wx || !f.wx.cloud) continue;
          apps.push({
            appId: this._getAppIdFromFrame(f),
            env: this._getEnvFromFrame(f),
            inited: !!(f.wx.cloud._config || f.wx.cloud.inited)
          });
        } catch(e) {}
      }
      return {
        ok: apps.length > 0,
        reason: apps.length === 0 ? 'wx.cloud not available' : undefined,
        hasCloud: apps.length > 0,
        apps: apps,
        // 兼容旧接口
        appId: apps.length > 0 ? apps[0].appId : '',
        env: apps.length > 0 ? apps[0].env : null,
        inited: apps.length > 0 ? apps[0].inited : false
      };
    },

    // ── 通用工具 ──
    _safeClone: function(obj) {
      try { return JSON.parse(JSON.stringify(obj)); } catch(e) { return String(obj); }
    },

    // `calledAt` is the moment the wrapped API was invoked. The wrappers build
    // their record at the settle point, so without it `ts` (and therefore the
    // update frame's `durationMs = settledAt - ts`) described the callback, not
    // the call: every settled frame reported ~0ms. Callers that already record
    // at call time (the direct wx.cloud hook) omit it and get Date.now().
    _record: function(type, name, appId, data, result, status, error, calledAt) {
      var r = {
        type: type, name: name, appId: appId,
        data: data, timestamp: new Date().toLocaleTimeString(),
        ts: calledAt === undefined ? Date.now() : calledAt,
        status: status || 'pending'
      };
      if (result !== undefined) r.result = result;
      if (error !== undefined) r.error = error;
      var seq = pushRecord(r);
      // Unlike wxapi (which records at call time and settles from the callback),
      // the cloud wrappers build the record at the settle point, so a record
      // carrying a final status is already settled when it is created: emit its
      // update frame here. Every rid then has exactly one frame - records the
      // direct hook created as 'pending' get theirs from settleBySeq - and the
      // shell can patch the row's status/duration without waiting for a second
      // delivery.
      if (r.status !== 'pending') pushUpdate(r);
      return seq;
    },

    _active: false,
    _shallowCopy: function(src) {
      var dst = {};
      if (!src || typeof src !== 'object') return dst;
      for (var k in src) {
        if (Object.prototype.hasOwnProperty.call(src, k)) dst[k] = src[k];
      }
      return dst;
    },

    // ── 通用 hook 包装器 ──
    _wrapMethod: function(cloud, method, type, nameExtract, appId, origStore) {
      var orig = cloud[method];
      if (!orig || typeof orig !== 'function') return false;
      // Idempotent: the frame scan and the direct wx.cloud hook must never
      // wrap the same method twice, or every call is captured twice.
      if (orig._wxtapHooked) return false;
      origStore[method] = orig.bind(cloud);
      var self = this;
      var installGen = self._installGen;
      var isActive = function() { return self._active && self._installGen === installGen; };
      var wrapped = function(rawOptions) {
        if (!isActive()) return origStore[method].apply(cloud, arguments);
        var options = rawOptions || {};
        var callName = nameExtract ? nameExtract(options) : method;
        var callData = {};
        if (options && typeof options === 'object') {
          var optKeys = [];
          try { optKeys = Object.keys(options); } catch (e) {}
          for (var ok = 0; ok < optKeys.length; ok++) {
            var oKey = optKeys[ok];
            if (oKey === 'success' || oKey === 'fail' || oKey === 'complete' || oKey === 'filePath' || oKey === 'tempFilePath') continue;
            try { callData[oKey] = self._safeClone(options[oKey]); } catch (e) {}
          }
        }
        // The record is built when the call settles, so the call moment has to
        // be captured here or the settled frame reports a ~0ms duration.
        var calledAt = Date.now();

        var recorded = false;
        var origSuccess = typeof options.success === 'function' ? options.success : null;
        var origFail = typeof options.fail === 'function' ? options.fail : null;
        var origComplete = typeof options.complete === 'function' ? options.complete : null;
        var hasCb = !!(origSuccess || origFail || origComplete);

        // Preserve WeChat's Promise-vs-callback contract: wx.cloud returns
        // undefined instead of a Promise whenever success/fail/complete exists
        // on the options argument, so only attach callbacks when the caller
        // opted into callback mode (and do so on a shallow copy).
        var passArg = rawOptions;
        if (hasCb) {
          var callOpts = self._shallowCopy(options);
          callOpts.success = function(res) {
            if (!recorded && isActive()) { recorded = true; self._record(type, callName, appId, callData, self._safeClone(res), 'success', undefined, calledAt); }
            if (origSuccess) origSuccess.call(this, res);
          };
          callOpts.fail = function(err) {
            if (!recorded && isActive()) { recorded = true; self._record(type, callName, appId, callData, null, 'fail', err ? (err.errMsg || JSON.stringify(err)) : 'unknown', calledAt); }
            if (origFail) origFail.call(this, err);
          };
          callOpts.complete = function(res) {
            if (!recorded && isActive()) {
              recorded = true;
              var errMsg = res && typeof res.errMsg === 'string' ? res.errMsg : '';
              if (/:fail/i.test(errMsg)) {
                self._record(type, callName, appId, callData, null, 'fail', errMsg, calledAt);
              } else {
                self._record(type, callName, appId, callData, self._safeClone(res), 'success', undefined, calledAt);
              }
            }
            if (origComplete) origComplete.call(this, res);
          };
          passArg = callOpts;
        }

        var ret = hasCb
          ? origStore[method].apply(cloud, [passArg].concat(Array.prototype.slice.call(arguments, 1)))
          : origStore[method].apply(cloud, arguments);
        if (ret && typeof ret.then === 'function') {
          ret.then(function(res) {
            if (!recorded && isActive()) { recorded = true; self._record(type, callName, appId, callData, self._safeClone(res), 'success', undefined, calledAt); }
          })['catch'](function(err) {
            if (!recorded && isActive()) { recorded = true; self._record(type, callName, appId, callData, null, 'fail', err ? (err.errMsg || JSON.stringify(err)) : 'unknown', calledAt); }
          });
        }
        return ret;
      };
      wrapped._wxtapHooked = true;
      origStore['__wrapped_' + method] = wrapped;
      cloud[method] = wrapped;
      return true;
    },

    // ── Hook 数据库 ──
    _hookDatabase: function(cloud, appId, origStore) {
      var origDb = cloud.database;
      if (!origDb || origDb._wxtapHooked) return;
      origStore['database'] = origDb.bind(cloud);
      var self = this;
      var installGen = self._installGen;

      var wrappedDb = function() {
        var db = origStore['database'].apply(cloud, arguments);
        if (!db || !self._active || self._installGen !== installGen) return db;
        self._proxyDbCollection(db, appId);
        return db;
      };
      self._markHiddenFlag(wrappedDb, '_wxtapHooked');
      origStore['__wrapped_database'] = wrappedDb;
      cloud.database = wrappedDb;
    },

    _proxyQuery: function(q, collName, appId, queryMeta) {
      if (!q || (typeof q !== 'object' && typeof q !== 'function') || Object.prototype.hasOwnProperty.call(q, '_wxtapQueryProxied')) return q;
      this._markHiddenFlag(q, '_wxtapQueryProxied');
      var self = this;
      var box = { __wxtapMetaBox: true, current: queryMeta || null };
      ['get', 'update', 'remove', 'count'].forEach(function(m) {
        if (typeof q[m] === 'function') {
          self._wrapTerminal(q, m, null, collName, appId, box);
        }
      });
      ['where', 'orderBy', 'limit', 'skip', 'field'].forEach(function(builder) {
        if (typeof q[builder] !== 'function' || Object.prototype.hasOwnProperty.call(q[builder], '_wxtapHooked')) return;
        var origBuilder = q[builder];
        var wrappedBuilder = function() {
          var receiver = this || q;
          var next = origBuilder.apply(receiver, arguments);
          var nextMeta = box.current ? self._shallowCopy(box.current) : {};
          if (builder === 'where') nextMeta.where = self._safeClone(arguments[0]);
          else if (builder === 'orderBy') nextMeta.orderBy = [arguments[0], arguments[1]];
          else if (builder === 'limit') nextMeta.limit = arguments[0];
          else if (builder === 'skip') nextMeta.skip = arguments[0];
          else if (builder === 'field') nextMeta.field = self._safeClone(arguments[0]);
          if (next === receiver || next === q) {
            box.current = nextMeta;
            return next;
          }
          return self._proxyQuery(next, collName, appId, nextMeta);
        };
        self._markHiddenFlag(wrappedBuilder, '_wxtapHooked');
        try { q[builder] = wrappedBuilder; } catch (e) {}
      });
      return q;
    },

    _proxyAggregate: function(agg, collName, appId) {
      if (!agg || (typeof agg !== 'object' && typeof agg !== 'function') || Object.prototype.hasOwnProperty.call(agg, '_wxtapAggProxied')) return agg;
      this._markHiddenFlag(agg, '_wxtapAggProxied');
      var self = this;
      if (typeof agg.end === 'function') {
        self._wrapTerminal(agg, 'end', 'db.aggregate', collName, appId);
      }
      [
        'addFields', 'bucket', 'bucketAuto', 'count', 'geoNear', 'group',
        'limit', 'lookup', 'match', 'project', 'replaceRoot', 'sample',
        'skip', 'sort', 'sortByCount', 'unwind'
      ].forEach(function(stage) {
        if (typeof agg[stage] !== 'function' || Object.prototype.hasOwnProperty.call(agg[stage], '_wxtapHooked')) return;
        var origStage = agg[stage];
        var wrappedStage = function() {
          var receiver = this || agg;
          var next = origStage.apply(receiver, arguments);
          return self._proxyAggregate(next, collName, appId);
        };
        self._markHiddenFlag(wrappedStage, '_wxtapHooked');
        try { agg[stage] = wrappedStage; } catch (e) {}
      });
      return agg;
    },

    _proxyDbCollection: function(db, appId) {
      var origCol = db.collection;
      if (!origCol) return;
      // Miniapps re-acquire the database handle per operation; proxying the
      // same instance twice would capture every terminal call twice.
      if (Object.prototype.hasOwnProperty.call(db, '_wxtapDbProxied')) return;
      this._markHiddenFlag(db, '_wxtapDbProxied');
      var self = this;
      var installGen = self._installGen;

      var wrappedCol = function(collName) {
        var receiver = this || db;
        var col = origCol.call(receiver, collName);
        if (!col || !self._active || self._installGen !== installGen) return col;
        if (Object.prototype.hasOwnProperty.call(col, '_wxtapColProxied')) return col;
        self._markHiddenFlag(col, '_wxtapColProxied');

        // Hook 终端操作及链式 Query 构建器
        if (typeof col.add === 'function') self._wrapTerminal(col, 'add', 'db.add', collName, appId);
        self._proxyQuery(col, collName, appId, null);

        // Hook doc()
        if (typeof col.doc === 'function' && !Object.prototype.hasOwnProperty.call(col.doc, '_wxtapHooked')) {
          var origDoc = col.doc;
          var wrappedDoc = function(docId) {
            var ref = origDoc.call(this || col, docId);
            if (!ref) return ref;
            ['get', 'update', 'set', 'remove'].forEach(function(m) {
              if (typeof ref[m] === 'function') self._wrapTerminal(ref, m, 'db.doc.' + m, collName + '/' + docId, appId);
            });
            return ref;
          };
          self._markHiddenFlag(wrappedDoc, '_wxtapHooked');
          try { col.doc = wrappedDoc; } catch (e) {}
        }

        // Hook aggregate() 及管道阶段
        if (typeof col.aggregate === 'function' && !Object.prototype.hasOwnProperty.call(col.aggregate, '_wxtapHooked')) {
          var origAgg = col.aggregate;
          var wrappedAgg = function() {
            var agg = origAgg.apply(this || col, arguments);
            return self._proxyAggregate(agg, collName, appId);
          };
          self._markHiddenFlag(wrappedAgg, '_wxtapHooked');
          try { col.aggregate = wrappedAgg; } catch (e) {}
        }

        return col;
      };
      db.collection = wrappedCol;
      this._proxiedDbs.push({ db: db, origCol: origCol, wrappedCol: wrappedCol });
    },

    // 包装一个终端方法（支持 callback + promise）
    _wrapTerminal: function(obj, method, type, name, appId, extraData) {
      if (obj[method] && Object.prototype.hasOwnProperty.call(obj[method], '_wxtapHooked')) return;
      var orig = obj[method];
      var self = this;
      var installGen = self._installGen;
      var isActive = function() { return self._active && self._installGen === installGen; };
      var wrappedTerminal = function(rawOpts) {
        var receiver = this || obj;
        if (!isActive()) return orig.apply(receiver, arguments);
        var opts = rawOpts || {};
        var resolvedExtra = (extraData && typeof extraData === 'object' && Object.prototype.hasOwnProperty.call(extraData, '__wxtapMetaBox'))
          ? extraData.current
          : extraData;
        var resolvedType = type || ((resolvedExtra ? 'db.where.' : 'db.') + method);
        var callData = resolvedExtra ? self._safeClone(resolvedExtra) : {};
        if (opts.data) callData.data = self._safeClone(opts.data);
        // Same reason as _wrapMethod: the record is written at the settle
        // point, so the call moment is captured here.
        var calledAt = Date.now();

        var recorded = false;
        var origSuccess = typeof opts.success === 'function' ? opts.success : null;
        var origFail = typeof opts.fail === 'function' ? opts.fail : null;
        var origComplete = typeof opts.complete === 'function' ? opts.complete : null;
        var hasCb = !!(origSuccess || origFail || origComplete);

        var passArg = rawOpts;
        if (hasCb) {
          var callOpts = self._shallowCopy(opts);
          callOpts.success = function(res) {
            if (!recorded && isActive()) { recorded = true; self._record(resolvedType, name, appId, callData, self._safeClone(res), 'success', undefined, calledAt); }
            if (origSuccess) origSuccess.call(this, res);
          };
          callOpts.fail = function(err) {
            if (!recorded && isActive()) { recorded = true; self._record(resolvedType, name, appId, callData, null, 'fail', err ? (err.errMsg || JSON.stringify(err)) : 'unknown', calledAt); }
            if (origFail) origFail.call(this, err);
          };
          callOpts.complete = function(res) {
            if (!recorded && isActive()) {
              recorded = true;
              var errMsg = res && typeof res.errMsg === 'string' ? res.errMsg : '';
              if (/:fail/i.test(errMsg)) {
                self._record(resolvedType, name, appId, callData, null, 'fail', errMsg, calledAt);
              } else {
                self._record(resolvedType, name, appId, callData, self._safeClone(res), 'success', undefined, calledAt);
              }
            }
            if (origComplete) origComplete.call(this, res);
          };
          passArg = callOpts;
        }

        var ret = hasCb
          ? orig.apply(receiver, [passArg].concat(Array.prototype.slice.call(arguments, 1)))
          : orig.apply(receiver, arguments);
        if (ret && typeof ret.then === 'function') {
          ret.then(function(res) {
            if (!recorded && isActive()) { recorded = true; self._record(resolvedType, name, appId, callData, self._safeClone(res), 'success', undefined, calledAt); }
          })['catch'](function(err) {
            if (!recorded && isActive()) { recorded = true; self._record(resolvedType, name, appId, callData, null, 'fail', err ? (err.errMsg || JSON.stringify(err)) : 'unknown', calledAt); }
          });
        }
        return ret;
      };
      this._markHiddenFlag(wrappedTerminal, '_wxtapHooked');
      try { obj[method] = wrappedTerminal; } catch (e) {}
    },

    // ── 已知方法的类型和名称提取器 ──
    _knownMethods: {
      'callFunction':     { type: 'function',  ne: function(o) { return o.name || 'unknown'; } },
      'uploadFile':       { type: 'storage',   ne: function(o) { return 'uploadFile: ' + (o.cloudPath || ''); } },
      'downloadFile':     { type: 'storage',   ne: function(o) { return 'downloadFile: ' + (o.fileID || ''); } },
      'deleteFile':       { type: 'storage',   ne: function(o) { return 'deleteFile(' + (o.fileList||[]).length + ')'; } },
      'getTempFileURL':   { type: 'storage',   ne: function(o) { return 'getTempFileURL(' + (o.fileList||[]).length + ')'; } },
      'callContainer':    { type: 'container', ne: function(o) { return o.path || 'callContainer'; } },
      'connectContainer': { type: 'container', ne: function(o) { return 'connectContainer: ' + (o.service || ''); } }
    },
    _skipProps: { 'init':1, 'database':1, 'Cloud':1, 'CloudID':1, 'CDN':1, 'constructor':1, 'prototype':1, '__proto__':1 },

    _hookCloudConstructor: function(cloud, appId, origStore) {
      var OrigCloud = cloud && cloud.Cloud;
      if (typeof OrigCloud !== 'function' || OrigCloud._wxtapHooked) return;
      var self = this;
      origStore['Cloud'] = OrigCloud;
      var WrappedCloud = function(opts) {
        var inst = new OrigCloud(opts);
        if (self._active && inst) {
          var instAppId = (opts && (opts.resourceAppid || opts.appid)) || appId;
          self._hookOneCloud(inst, instAppId);
        }
        return inst;
      };
      WrappedCloud.prototype = OrigCloud.prototype;
      WrappedCloud._wxtapHooked = true;
      origStore['__wrapped_Cloud'] = WrappedCloud;
      try { cloud.Cloud = WrappedCloud; } catch (e) {}
    },

    // ── 对一个 cloud 实例安装全部 hook ──
    _hookOneCloud: function(cloud, appId) {
      var origStore = {};
      var hookedList = [];

      // 动态枚举所有方法
      var keys = [];
      try { keys = Object.keys(cloud); } catch(e) {}
      try {
        var proto = Object.getPrototypeOf(cloud);
        if (proto) {
          var pk = Object.getOwnPropertyNames(proto);
          for (var i = 0; i < pk.length; i++) { if (keys.indexOf(pk[i]) === -1) keys.push(pk[i]); }
        }
      } catch(e) {}

      for (var i = 0; i < keys.length; i++) {
        var k = keys[i];
        var firstCh = k.charAt(0);
        if (this._skipProps[k] || firstCh === '_' || (firstCh >= 'A' && firstCh <= 'Z')) continue;
        try { if (typeof cloud[k] !== 'function') continue; } catch(e) { continue; }

        var known = this._knownMethods[k];
        var type = known ? known.type : 'cloud';
        var ne = known ? known.ne : (function(name) { return function() { return name; }; })(k);

        if (this._wrapMethod(cloud, k, type, ne, appId, origStore)) {
          hookedList.push(k);
        }
      }

      // 数据库与多环境 Cloud 构造器特殊处理
      this._hookDatabase(cloud, appId, origStore);
      this._hookCloudConstructor(cloud, appId, origStore);

      this._hookedClouds.push({ cloud: cloud, appId: appId, origMethods: origStore });
      return hookedList;
    },

    // ── 自动扫描所有 frame 并 hook ──
    autoHookScan: function() {
      var frames = this._findAllFrames();
      var newApps = [];
      for (var i = 0; i < frames.length; i++) {
        var f = frames[i];
        try {
          if (!f.wx || !f.wx.cloud) continue;
          var cloud = f.wx.cloud;
          // 检查是否已经 hook 过这个 cloud 实例
          var alreadyHooked = false;
          for (var j = 0; j < this._hookedClouds.length; j++) {
            if (this._hookedClouds[j].cloud === cloud) { alreadyHooked = true; break; }
          }
          if (alreadyHooked) continue;

          var appId = this._getAppIdFromFrame(f);
          var methods = this._hookOneCloud(cloud, appId);
          newApps.push({ appId: appId, methods: methods });
        } catch(e) {}
      }
      return newApps;
    },

    // ── 公开 API ──
    installHook: function() {
      if (!this._active) {
        this._installGen += 1;
        this._active = true;
      }
      var newApps = this.autoHookScan();
      this._hookBridge();

      // 直接 hook 全局 wx.cloud.callFunction（最可靠的方式）
      this._directHookWxCloud();

      if (this._hookedClouds.length === 0 && !this._bridgeHooked && !this._directHooked) {
        this._active = false;
        return { ok: false, reason: 'wx.cloud not available in any frame' };
      }
      // 启动自动扫描定时器（每 3 秒扫描新 frame）
      this._startAutoScan();
      return {
        ok: true,
        totalHooked: this._hookedClouds.length,
        directHooked: !!this._directHooked,
        newApps: newApps,
        hookedMethods: newApps.length > 0 ? newApps[0].methods : []
      };
    },

    // 直接 hook wx.cloud 核心方法，不依赖 frame 扫描
    _directHooked: false,
    _directOrigs: [],
    _directHookWxCloud: function() {
      if (this._directHooked) return;
      var self = this;
      try {
        if (typeof wx === 'undefined' || !wx.cloud || !wx.cloud.callFunction) return;
        var appId = '';
        try {
          var info = wx.getAccountInfoSync && wx.getAccountInfoSync();
          if (info && info.miniProgram) appId = info.miniProgram.appId || '';
        } catch(e) {}
        if (!appId) appId = this._getAppIdFromFrame(_global);

        var _hookOne = function(method, type, nameExtract) {
          if (!wx.cloud[method] || typeof wx.cloud[method] !== 'function') return;
          // The frame scan may already have wrapped this method; wrapping it
          // again would record every call twice.
          if (wx.cloud[method]._wxtapHooked) return;
          var orig = wx.cloud[method];
          var installGen = self._installGen;
          var isActive = function() { return self._active && self._installGen === installGen; };
          var wrapped = function(rawOptions) {
            if (!isActive()) return orig.apply(wx.cloud, arguments);
            var options = rawOptions || {};
            var callName = nameExtract(options);
            var callData = {};
            if (options && typeof options === 'object') {
              var optKeys = [];
              try { optKeys = Object.keys(options); } catch (e) {}
              for (var ok = 0; ok < optKeys.length; ok++) {
                var oKey = optKeys[ok];
                if (oKey === 'success' || oKey === 'fail' || oKey === 'complete' || oKey === 'filePath' || oKey === 'tempFilePath') continue;
                try { callData[oKey] = self._safeClone(options[oKey]); } catch (e) {}
              }
            }

            var seq = self._record(type, callName, appId, callData, null, 'pending');

            var origSuccess = typeof options.success === 'function' ? options.success : null;
            var origFail = typeof options.fail === 'function' ? options.fail : null;
            var origComplete = typeof options.complete === 'function' ? options.complete : null;
            var hasCb = !!(origSuccess || origFail || origComplete);

            var passArg = rawOptions;
            if (hasCb) {
              var callOpts = self._shallowCopy(options);
              callOpts.success = function(res) {
                if (isActive()) settleIfPending(seq, 'success', self._safeClone(res), undefined);
                if (origSuccess) origSuccess.call(this, res);
              };
              callOpts.fail = function(err) {
                if (isActive()) settleIfPending(seq, 'fail', undefined, err ? (err.errMsg || JSON.stringify(err)) : 'unknown');
                if (origFail) origFail.call(this, err);
              };
              callOpts.complete = function(res) {
                if (isActive()) {
                  var errMsg = res && typeof res.errMsg === 'string' ? res.errMsg : '';
                  if (/:fail/i.test(errMsg)) {
                    settleIfPending(seq, 'fail', undefined, errMsg);
                  } else {
                    settleIfPending(seq, 'success', self._safeClone(res), undefined);
                  }
                }
                if (origComplete) origComplete.call(this, res);
              };
              passArg = callOpts;
            }

            var ret = hasCb
              ? orig.apply(wx.cloud, [passArg].concat(Array.prototype.slice.call(arguments, 1)))
              : orig.apply(wx.cloud, arguments);

            if (ret && typeof ret.then === 'function') {
              ret.then(function(res) {
                if (isActive()) settleIfPending(seq, 'success', self._safeClone(res), undefined);
              })['catch'](function(err) {
                if (isActive()) settleIfPending(seq, 'fail', undefined, err ? (err.errMsg || JSON.stringify(err)) : 'unknown');
              });
            }
            return ret;
          };
          wrapped._wxtapHooked = true;
          wx.cloud[method] = wrapped;
          self._directOrigs.push({ target: wx.cloud, method: method, orig: orig, wrapped: wrapped });
        };

        _hookOne('callFunction', 'function', function(o) { return o.name || 'unknown'; });
        _hookOne('callContainer', 'container', function(o) { return o.path || 'callContainer'; });
        _hookOne('connectContainer', 'container', function(o) { return 'connectContainer: ' + (o.service || ''); });

        this._directHooked = true;
      } catch(e) {}
    },

    _startAutoScan: function() {
      if (this._autoHookTimer) return;
      this.autoHookEnabled = true;
      var self = this;
      this._autoHookTimer = setInterval(function() {
        if (!self.autoHookEnabled) return;
        self.autoHookScan();
        self._hookBridge();
      }, 3000);
    },

    stopAutoHook: function() {
      this.autoHookEnabled = false;
      if (this._autoHookTimer) {
        clearInterval(this._autoHookTimer);
        this._autoHookTimer = null;
      }
    },

    uninstallHook: function() {
      this._active = false;
      this._installGen += 1;
      this.stopAutoHook();
      for (var pi = 0; pi < this._proxiedDbs.length; pi++) {
        var pd = this._proxiedDbs[pi];
        try {
          if (pd.db.collection === pd.wrappedCol) pd.db.collection = pd.origCol;
          delete pd.db._wxtapDbProxied;
        } catch(e) {}
      }
      this._proxiedDbs = [];
      for (var i = 0; i < this._hookedClouds.length; i++) {
        var entry = this._hookedClouds[i];
        try {
          for (var m in entry.origMethods) {
            if (m.indexOf('__wrapped_') === 0) continue;
            try {
              var wrappedFn = entry.origMethods['__wrapped_' + m];
              if (!wrappedFn || entry.cloud[m] === wrappedFn) {
                entry.cloud[m] = entry.origMethods[m];
              }
            } catch(e) {}
          }
        } catch(e) {}
      }
      this._hookedClouds = [];
      for (var di = 0; di < this._directOrigs.length; di++) {
        var d = this._directOrigs[di];
        try {
          if (d.target[d.method] === d.wrapped) d.target[d.method] = d.orig;
        } catch(e) {}
      }
      this._directOrigs = [];
      this._directHooked = false;
      // Restore bridge wrappers across all frames without clobbering an outer
      // wrapper (e.g. wxapi) installed after us: if an outer wrapper sits on
      // top, mark this bridge target inactive so it passes straight through.
      for (var bi = 0; bi < this._bridgeTargets.length; bi++) {
        var bt = this._bridgeTargets[bi];
        bt.active = false;
        try {
          delete bt.bridge._cloudAuditHooked;
          if (bt.bridge.invoke === bt.wrappedInvoke) {
            bt.bridge.invoke = bt.origInvoke;
          }
        } catch(e) {}
      }
      this._bridgeTargets = [];
      this._bridgeTarget = null;
      this._bridgeHooked = false;
    },

    getHookedCalls: function() {
      var out = [];
      for (var i = 0; i < drainState.buffer.length; i++) {
        out.push(drainState.buffer[i].record);
      }
      return out;
    },
    clearHookedCalls: function() {
      // Both buffers drop their contents; neither sequence rewinds, so an
      // acknowledged consumer still sees everything captured from here on. The
      // drop counters describe what is (no longer) in the buffers, so they
      // restart with them.
      drainState.buffer = [];
      drainState.updates = [];
      drainState.droppedRecords = 0;
      drainState.droppedUpdates = 0;
      drainState.accountedSeq = drainState.seq;
      drainState.accountedUpdateSeq = drainState.updateSeq;
    },

    getHookedApps: function() {
      var apps = [];
      for (var i = 0; i < this._hookedClouds.length; i++) {
        apps.push(this._hookedClouds[i].appId);
      }
      return apps;
    },

    getDiscoveredFunctions: function() {
      var map = {};
      var calls = this.getHookedCalls();
      for (var i = 0; i < calls.length; i++) {
        var c = calls[i];
        var key = (c.type || 'function') + ':' + c.appId + ':' + c.name;
        if (!map[key]) {
          map[key] = { name: c.name, type: c.type || 'function', appId: c.appId || '', params: [], count: 0 };
        }
        map[key].count++;
        if (c.data && typeof c.data === 'object') {
          var keys = Object.keys(c.data);
          for (var k = 0; k < keys.length; k++) {
            if (map[key].params.indexOf(keys[k]) === -1) map[key].params.push(keys[k]);
          }
        }
      }
      var result = [];
      for (var k in map) { result.push(map[k]); }
      return result;
    },

    // ── 补充扫描 ──
    scanCloudFunctions: function() {
      var frames = this._findAllFrames();
      var found = {};
      for (var fi = 0; fi < frames.length; fi++) {
        var f = frames[fi];
        var appId = this._getAppIdFromFrame(f);
        var appCodes = [];
        try { if (f.__wxAppCode__) appCodes.push(f.__wxAppCode__); } catch(e) {}
        for (var a = 0; a < appCodes.length; a++) {
          var code = appCodes[a];
          for (var key in code) {
            try {
              var val = code[key];
              var src = typeof val === 'string' ? val :
                        (typeof val === 'function' ? val.toString() : null);
              if (src && src.length > 20) {
                if (src.indexOf('callFunction') !== -1) this._extractCalls(src, found, appId);
                if (src.indexOf('.collection(') !== -1) this._extractDbOps(src, found, appId);
                this._extractFileOps(src, found, appId);
              }
            } catch(e) {}
          }
        }
      }
      var result = [];
      for (var key in found) {
        result.push({ name: found[key].name, type: found[key].type, appId: found[key].appId || '', params: found[key].params, count: found[key].count });
      }
      return result;
    },

    _sliceBalancedObject: function(src, openIndex, maxLen) {
      var limit = Math.min(openIndex + maxLen, src.length);
      var depth = 0;
      var quote = '';
      for (var idx = openIndex; idx < limit; idx++) {
        var ch = src.charAt(idx);
        if (quote) {
          if (ch === '\\') { idx++; continue; }
          if (ch === quote) quote = '';
          continue;
        }
        if (ch === '"' || ch === '\'' || ch === '`') { quote = ch; continue; }
        if (ch === '{') depth++;
        else if (ch === '}') {
          depth--;
          if (depth === 0) return src.substring(openIndex, idx + 1);
        }
      }
      return src.substring(openIndex, limit);
    },

    _extractCalls: function(src, found, appId) {
      var re = /callFunction\s*\(\s*\{/g;
      var m;
      while ((m = re.exec(src)) !== null) {
        var openBrace = m.index + m[0].length - 1;
        var objText = this._sliceBalancedObject(src, openBrace, 1500);
        var nm = objText.match(/\bname\s*:\s*["']([^"']+)["']/);
        if (!nm) continue;
        var key = (appId || '') + ':fn:' + nm[1];
        if (!found[key]) found[key] = { name: nm[1], type: 'function', appId: appId, params: [], count: 0 };
        found[key].count++;
        var dm = objText.match(/\bdata\s*:\s*\{/);
        if (dm) {
          var dataStart = objText.indexOf('{', dm.index);
          var dataObj = this._sliceBalancedObject(objText, dataStart, 600);
          var inner = dataObj.slice(1, -1);
          var fields = inner.match(/([A-Za-z_$][\w$]*)\s*:/g);
          if (fields) {
            for (var i = 0; i < fields.length; i++) {
              var fn = fields[i].replace(/\s*:$/, '');
              if (fn !== 'name' && fn !== 'success' && fn !== 'fail' && fn !== 'complete'
                  && found[key].params.indexOf(fn) === -1) found[key].params.push(fn);
            }
          }
        }
      }
    },

    _extractDbOps: function(src, found, appId) {
      var re = /\.collection\s*\(\s*["']([^"']+)["']\s*\)/g;
      var m;
      while ((m = re.exec(src)) !== null) {
        var key = (appId || '') + ':db:' + m[1];
        if (!found[key]) found[key] = { name: m[1], type: 'database', appId: appId, params: [], count: 0 };
        found[key].count++;
        var semi = src.indexOf(';', m.index);
        var endBound = Math.min(m.index + 300, src.length);
        if (semi !== -1 && semi < endBound) endBound = semi;
        var after = src.substring(m.index, endBound);
        ['add','get','update','remove','count','aggregate','doc','where'].forEach(function(op) {
          if (after.indexOf('.' + op + '(') !== -1 && found[key].params.indexOf(op) === -1)
            found[key].params.push(op);
        });
      }
    },

    _extractFileOps: function(src, found, appId) {
      var re = /(?:wx\.)?cloud\.(uploadFile|downloadFile|deleteFile|getTempFileURL)\s*\(/g;
      var m;
      while ((m = re.exec(src)) !== null) {
        var opName = m[1];
        var key = (appId || '') + ':storage:' + opName;
        if (!found[key]) found[key] = { name: opName, type: 'storage', appId: appId, params: [], count: 0 };
        found[key].count++;
      }
    },

    // ── 手动调用云函数 ──
    callFunction: function(name, data) {
      // 从已 hook 的 cloud 中找一个可用的 callFunction
      var caller = null;
      for (var i = 0; i < this._hookedClouds.length; i++) {
        var entry = this._hookedClouds[i];
        if (entry.origMethods['callFunction']) {
          caller = entry.origMethods['callFunction'];
          break;
        }
      }
      if (!caller) {
        // 没 hook 过则尝试直接找
        var frames = this._findAllFrames();
        for (var i = 0; i < frames.length; i++) {
          try {
            if (frames[i].wx && frames[i].wx.cloud && frames[i].wx.cloud.callFunction) {
              caller = frames[i].wx.cloud.callFunction.bind(frames[i].wx.cloud);
              break;
            }
          } catch(e) {}
        }
      }
      if (!caller) return Promise.resolve({ ok: false, reason: 'wx.cloud not available' });

      return new Promise(function(resolve) {
        var t = setTimeout(function() {
          resolve({ ok: true, status: 'timeout', error: '调用超时(10s)' });
        }, 10000);
        caller({
          name: name, data: data || {},
          success: function(res) {
            clearTimeout(t);
            var payload = (res && typeof res === 'object' && ('result' in res)) ? res.result : res;
            try {
              resolve({ ok: true, status: 'success', result: payload === undefined ? null : JSON.parse(JSON.stringify(payload)) });
            } catch(e) {
              resolve({ ok: true, status: 'success', result: String(payload) });
            }
          },
          fail: function(err) {
            clearTimeout(t);
            resolve({ ok: true, status: 'fail', error: err ? (err.errMsg || JSON.stringify(err)) : 'unknown' });
          }
        });
      });
    },

    // ── Hook WeixinJSBridge.invoke 捕获底层 operateWXData 调用 ──
    _bridgeHooked: false,
    _bridgeTarget: null,
    _bridgeTargets: [],
    _hookBridge: function() {
      var self = this;
      var frames = this._findAllFrames();
      for (var fi = 0; fi < frames.length; fi++) {
        var f = frames[fi];
        try {
          var bridge = f.WeixinJSBridge;
          if (!bridge || !bridge.invoke || bridge._cloudAuditHooked) continue;
          bridge._cloudAuditHooked = true;
          (function(b) {
            var origInvoke = b.invoke;
            var target = { bridge: b, origInvoke: origInvoke, wrappedInvoke: null, active: true };
            var wrappedInvoke = function(method, params, callback) {
              if (target.active && self._active && (method === 'operateWXData' || method === 'operateCloudFunction')) {
                var callData = self._safeClone(params || {});
                var appId = callData.app_id || callData.appId || '';
                var apiName = '';
                try {
                  var d = typeof callData.data === 'string' ? JSON.parse(callData.data) : callData.data;
                  apiName = d.api_name || d.name || method;
                } catch(e) { apiName = method; }

                // The bridge records when the platform answers, so the invoke
                // moment is what the frame's duration has to be measured from.
                var calledAt = Date.now();
                var wrappedCb = function(res) {
                  self._record('function', apiName, appId, callData, self._safeClone(res), 'success', undefined, calledAt);
                  if (callback) callback(res);
                };
                return origInvoke.call(b, method, params, wrappedCb);
              }
              return origInvoke.call(b, method, params, callback);
            };
            target.wrappedInvoke = wrappedInvoke;
            b.invoke = wrappedInvoke;
            self._bridgeTargets.push(target);
            self._bridgeTarget = target;
            self._bridgeHooked = true;
          })(bridge);
        } catch(e) {}
      }
    }
  };

  // seq+drain surface for the Core's hook.drain
  cloudAudit.drain = function(afterSeq, limit, afterUpdateSeq, updateLimit) {
    var records = drainRecords(afterSeq, limit);
    var updates = drainUpdates(
      afterUpdateSeq === undefined ? 0 : afterUpdateSeq,
      updateLimit === undefined ? DEFAULT_UPDATE_LIMIT : updateLimit
    );
    return {
      records: records.records,
      updates: updates.updates,
      nextSeq: records.nextSeq,
      nextUpdateSeq: updates.nextUpdateSeq,
      hasMore: records.hasMore,
      // Cumulative unread gaps; acknowledged retention is excluded.
      droppedRecords: drainState.droppedRecords,
      droppedUpdates: drainState.droppedUpdates
    };
  };
  // Preferred install name; installHook is an alternate name for install
  cloudAudit.install = cloudAudit.installHook;

  _global.cloudAudit = cloudAudit;
  // Also assign window.cloudAudit when window differs from the global
  if (typeof window !== 'undefined' && window !== _global) {
    window.cloudAudit = cloudAudit;
  }
})();
