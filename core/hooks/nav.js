/*
 * WxTap Core navigator hook.
 *
 * Injectable IIFE exposing window.nav. The re-inject guard supports switching
 * miniprograms. The navigator is a control hook (page config, navigation,
 * redirect guard) — it has no record stream, so hook.drain rejects it on the
 * Core side. Request capture is owned by the wxapi hook.
 *
 * Exposed API (invoked through CDP Runtime.evaluate):
 *   window.nav.allPages / tabBarPages / config / wxFrame
 *   window.nav.goTo(url) / switchTo(url) / _safeNavigate(url) / back(delta) / current()
 *   window.nav.pageStack()
 *   window.nav.enableRedirectGuard() / disableRedirectGuard()
 *   window.nav.getBlockedRedirects() / isRedirectGuardOn()
 */
(function() {
  // 防跳转拦截记录的上限：循环触发的强制跳转不会无限吃内存/拖垮回传。
  var REDIRECT_LOG_MAX = 200;
  // 允许重新注入以支持切换小程序
  if (window._wxtapNavReady && window.nav && window.nav.wxFrame) {
    // 检测 wxFrame 是否仍有效且未被卸载关闭
    try {
      var existingFrame = window.nav.wxFrame;
      var testConfig = !existingFrame.closed && existingFrame.__wxConfig;
      if (testConfig && testConfig.pages && existingFrame.wx) return; // 仍有效，跳过
    } catch(e) {}
  }
  window._wxtapNavReady = true;

  class WxTapNavigator {
    constructor() {
      this.wxFrame = null;
      this.config = null;
      this.allPages = [];
      this.tabBarPages = [];
      this._redirectGuard = false;
      this._blockedRedirects = [];
      this.init();
    }

    init() {
      if (!this.detectMiniProgramEnvironment()) {
        // 抛出去让 install 失败：留一个 wxFrame=null 的 window.nav 只会让之后每个
        // 导航调用在页面里抛出难懂的 TypeError，而 Go/界面还以为 hook 装好了。
        throw new Error('未检测到小程序环境：找不到持有 wx 的页面 frame');
      }
      this.loadConfiguration();
    }

    detectMiniProgramEnvironment() {
      if (typeof wx !== 'undefined' && typeof getCurrentPages !== 'undefined') {
        this.wxFrame = window;
        return true;
      }
      if (typeof window !== 'undefined' && window.frames) {
        for (let i = 0; i < window.frames.length; i++) {
          try {
            const frame = window.frames[i];
            if (frame.wx && frame.__wxConfig) {
              this.wxFrame = frame;
              return true;
            }
          } catch (e) {}
        }
      }
      try {
        if (window.parent && window.parent.frames) {
          for (let i = 0; i < window.parent.frames.length; i++) {
            try {
              const frame = window.parent.frames[i];
              if (frame.wx && frame.__wxConfig) {
                this.wxFrame = frame;
                return true;
              }
            } catch (e) {}
          }
        }
      } catch (e) {}
      return false;
    }

    loadConfiguration() {
      this.config = (this.wxFrame && this.wxFrame.__wxConfig) || {};
      this.allPages = [].concat(this.config.pages || []);

      // 补充分包页面
      var subPkgs = this.config.subPackages || this.config.subpackages || [];
      var allPages = this.allPages;
      subPkgs.forEach(function(pkg) {
        var cleanRoot = String((pkg && pkg.root) || '').replace(/^\/+|\/+$/g, '');
        (pkg.pages || []).forEach(function(page) {
          var cleanPage = String(page || '').replace(/^\/+/, '');
          var fullPath = cleanRoot ? (cleanRoot + '/' + cleanPage) : cleanPage;
          if (allPages.indexOf(fullPath) === -1) {
            allPages.push(fullPath);
          }
        });
      });

      // 去重
      var seen = {};
      this.allPages = this.allPages.filter(function(p) {
        if (seen[p]) return false;
        seen[p] = true;
        return true;
      });

      if (this.config.tabBar && this.config.tabBar.list) {
        this.tabBarPages = this.config.tabBar.list.map(function(tab) {
          return tab.pagePath.replace('.html', '');
        });
      }
    }

    // 获取原始导航方法（绕过防跳转 hook）
    _getNav(method) {
      if (this._redirectGuard) {
        if (method === 'redirectTo' && this._origRedirectTo) return this._origRedirectTo;
        if (method === 'reLaunch' && this._origReLaunch) return this._origReLaunch;
        if (method === 'navigateTo' && this._origNavigateTo) return this._origNavigateTo;
        // 工具自己的跳转/后退不能被自己的守卫拦下
        if (method === 'switchTab' && this._origSwitchTab) return this._origSwitchTab;
        if (method === 'navigateBack' && this._origNavigateBack) return this._origNavigateBack;
      }
      return this.wxFrame.wx[method];
    }

    // 导航动作一律返回 Promise<{ok, err}>：wx 的 success/fail 是回调，只有等它落定
    // 才知道到底跳没跳成。以前失败被吞掉，界面照样提示「已跳转」，自动遍历也永远
    // 计不到失败数。Go 侧用 runtime.evaluate 的 awaitPromise 取这个结果。
    _navPromise(run) {
      return new Promise(function(resolve) {
        var settled = false;
        function settle(ok, err) {
          if (settled) return;
          settled = true;
          resolve({ ok: ok, err: err || '' });
        }
        try {
          run(function(err) { settle(false, err); }, function() { settle(true, ''); });
        } catch (e) {
          settle(false, e && e.message ? e.message : String(e));
        }
      });
    }

    goTo(url) {
      var self = this;
      var rawUrl = String(url || '');
      var baseUrl = rawUrl.split('?')[0].split('#')[0];
      var normalizedBase = baseUrl.replace(/^\/+/, '');
      var isTabBar = this.tabBarPages.some(function(page) {
        return page.replace(/^\/+/, '') === normalizedBase;
      });
      return this._navPromise(function(onFail, onSuccess) {
        var targetUrl = isTabBar
          ? ('/' + normalizedBase)
          : (rawUrl.indexOf('/') === 0 ? rawUrl : '/' + rawUrl);
        var options = {
          url: targetUrl,
          success: onSuccess,
          fail: function(e) { onFail((e && e.errMsg) || 'navigateTo failed'); }
        };
        if (isTabBar) {
          // 走 _getNav：切 tab 也属于「工具自己的跳转」，守卫开启时必须绕过它，
          // 否则会被自己拦下——守卫的假 success 会让这里报 ok 而页面根本没动。
          self._getNav('switchTab').call(self.wxFrame.wx, options);
        } else {
          self._getNav('navigateTo').call(self.wxFrame.wx, options);
        }
      });
    }

    // 显式切 tab：goTo 按 tabBar 列表自行判断，switchTo 则是调用方明确要求
    // switchTab。目标不在 tabBar 里时 wx 会回 fail，必须如实报错，而不是退化
    // 成 navigateTo——那是一次语义不同的导航。
    switchTo(route) {
      var self = this;
      var rawRoute = String(route || '');
      return this._navPromise(function(onFail, onSuccess) {
        self._getNav('switchTab').call(self.wxFrame.wx, {
          url: rawRoute.indexOf('/') === 0 ? rawRoute : '/' + rawRoute,
          success: onSuccess,
          fail: function(e) { onFail((e && e.errMsg) || 'switchTab failed'); }
        });
      });
    }

    _safeNavigate(pageUrl) {
      var self = this;
      var rawPageUrl = String(pageUrl || '');
      return this._navPromise(function(onFail, onSuccess) {
        var url = rawPageUrl.indexOf('/') === 0 ? rawPageUrl : '/' + rawPageUrl;
        self._getNav('reLaunch').call(self.wxFrame.wx, {
          url: url,
          success: onSuccess,
          fail: function(first) {
            self._getNav('switchTab').call(self.wxFrame.wx, {
              url: url,
              success: onSuccess,
              fail: function(second) {
                self._getNav('redirectTo').call(self.wxFrame.wx, {
                  url: url,
                  success: onSuccess,
                  fail: function(third) {
                    onFail('reLaunch/switchTab/redirectTo 全部失败：' + ((third && third.errMsg) || (second && second.errMsg) || (first && first.errMsg) || ''));
                  }
                });
              }
            });
          }
        });
      });
    }

    redirectTo(route) {
      var self = this;
      var rawRoute = String(route || '');
      return this._navPromise(function(onFail, onSuccess) {
        // 走 _getNav：防跳转拦的是页面自己的调用，我们自己的导航必须绕过它，
        // 否则开启拦截后连「返回/重定向」都会被自己的守卫吃掉。
        self._getNav('redirectTo').call(self.wxFrame.wx, {
          url: rawRoute.indexOf('/') === 0 ? rawRoute : '/' + rawRoute,
          success: onSuccess,
          fail: function(e) { onFail((e && e.errMsg) || 'redirectTo failed'); }
        });
      });
    }

    back(delta) {
      var self = this;
      delta = delta || 1;
      return this._navPromise(function(onFail, onSuccess) {
        // 走 _getNav 拿原始方法：守卫开启时工具自己的后退不能被自己拦截
        self._getNav('navigateBack').call(self.wxFrame.wx, {
          delta: delta,
          success: onSuccess,
          fail: function(e) { onFail((e && e.errMsg) || 'navigateBack failed'); }
        });
      });
    }

    // 刷新当前页：带查询参数 reLaunch，失败降级 redirectTo。原来这段 IIFE 写在 Go 里
    // 且不等回调，失败被当成成功。
    refreshPage() {
      var self = this;
      var refreshed = '';
      return this._navPromise(function(onFail, onSuccess) {
        var frame = self.wxFrame;
        if (!frame || !frame.getCurrentPages) { onFail('no nav'); return; }
        var pages = frame.getCurrentPages();
        if (!pages || !pages.length) { onFail('no page'); return; }
        var cur = pages[pages.length - 1];
        var route = String(cur.route || cur.__route__ || '').replace(/^\/+/, '');
        if (!route) { onFail('no route'); return; }
        refreshed = route;
        var url = '/' + route;
        var opts = cur.options || {};
        var qs = Object.keys(opts).map(function(k) {
          return encodeURIComponent(k) + '=' + encodeURIComponent(opts[k]);
        }).join('&');
        if (qs) url += '?' + qs;
        self._getNav('reLaunch').call(frame.wx, {
          url: url,
          success: function() { onSuccess(); },
          fail: function() {
            self._getNav('redirectTo').call(frame.wx, {
              url: url,
              success: function() { onSuccess(); },
              fail: function(e) { onFail((e && e.errMsg) || 'reLaunch/redirectTo failed'); }
            });
          }
        });
      }).then(function(result) {
        result.route = refreshed;
        return result;
      });
    }

    current() {
      try {
        if (this.wxFrame.getCurrentPages) {
          var pages = this.wxFrame.getCurrentPages();
          if (pages.length > 0) {
            var cur = pages[pages.length - 1];
            return cur.route || cur.__route__ || '';
          }
        }
        return '';
      } catch (e) {
        return '';
      }
    }

    // 运行时页面栈：getCurrentPages() 每一层的路由与查询参数。
    // 与 allPages（配置里的页面全集）不同，这里只有真正入栈的页面。
    pageStack() {
      try {
        if (!this.wxFrame || !this.wxFrame.getCurrentPages) return [];
        var pages = this.wxFrame.getCurrentPages() || [];
        var out = [];
        for (var i = 0; i < pages.length; i++) {
          var page = pages[i] || {};
          out.push({
            route: page.route || page.__route__ || '',
            params: this._queryOf(page.options)
          });
        }
        return out;
      } catch (e) {
        return [];
      }
    }

    // options 里的值只保留可直接展示的标量：页面对象上的复杂值序列化后
    // 既撑大 drain 载荷，也没有展示价值。
    _queryOf(options) {
      var out = {};
      if (!options || typeof options !== 'object') return out;
      var keys = Object.keys(options);
      for (var i = 0; i < keys.length && i < 32; i++) {
        var value = options[keys[i]];
        var kind = typeof value;
        if (kind === 'string' || kind === 'number' || kind === 'boolean') {
          out[keys[i]] = String(value);
        }
      }
      return out;
    }

    enableRedirectGuard() {
      if (this._redirectGuard) return {ok:true, already:true};
      this._redirectGuard = true;
      this._blockedRedirects = [];
      var wx = this.wxFrame.wx;
      var self = this;
      this._origRedirectTo = wx.redirectTo;
      this._origReLaunch = wx.reLaunch;
      this._origNavigateTo = wx.navigateTo;
      this._origSwitchTab = wx.switchTab;
      this._origNavigateBack = wx.navigateBack;
      // 拦截记录要有界：被守卫拦下的页面若在循环里反复调 wx.redirectTo
      //（跳转死循环正是这个守卫的目标场景），无限追加会拖垮 getBlockedRedirects
      // 的一次性全量回传。保留最新的 REDIRECT_LOG_MAX 条。
      var pushBlocked = function(entry) {
        var log = self._blockedRedirects;
        if (log.length >= REDIRECT_LOG_MAX) log.shift();
        log.push(entry);
      };
      var makeGuard = function(type, origFn, includeUrl) {
        var wrapper = function(options) {
          if (!self._redirectGuard) {
            return origFn ? origFn.apply(wx, arguments) : undefined;
          }
          var url = includeUrl ? ((options && options.url) || '') : '';
          pushBlocked({type:type, url:url, time:new Date().toLocaleTimeString()});
          if (includeUrl) {
            console.warn('[防跳转] 已拦截 ' + type + ':', url);
          } else {
            console.warn('[防跳转] 已拦截 ' + type);
          }
          var resObj = {errMsg:type + ':ok'};
          var hasCb = !!(options && (typeof options.success === 'function' || typeof options.fail === 'function' || typeof options.complete === 'function'));
          if (options && typeof options.success === 'function') options.success(resObj);
          if (options && typeof options.complete === 'function') options.complete(resObj);
          if (!hasCb && typeof Promise === 'function') return Promise.resolve(resObj);
        };
        return wrapper;
      };
      this._guardRedirectTo = makeGuard('redirectTo', this._origRedirectTo, true);
      this._guardReLaunch = makeGuard('reLaunch', this._origReLaunch, true);
      this._guardNavigateTo = makeGuard('navigateTo', this._origNavigateTo, true);
      this._guardSwitchTab = makeGuard('switchTab', this._origSwitchTab, true);
      this._guardNavigateBack = makeGuard('navigateBack', this._origNavigateBack, false);
      wx.redirectTo = this._guardRedirectTo;
      wx.reLaunch = this._guardReLaunch;
      wx.navigateTo = this._guardNavigateTo;
      wx.switchTab = this._guardSwitchTab;
      wx.navigateBack = this._guardNavigateBack;
      return {ok:true};
    }

    disableRedirectGuard() {
      if (!this._redirectGuard) return;
      this._redirectGuard = false;
      var wx = this.wxFrame.wx;
      // Only overwrite wx.<method> if no outer hook (e.g. wxapi) was stacked on
      // top of our guard wrapper since enableRedirectGuard; if an outer hook is
      // active, our wrapper's `!self._redirectGuard` pass-through preserves both
      // the outer hook and the original function underneath.
      if (this._origRedirectTo && wx.redirectTo === this._guardRedirectTo) wx.redirectTo = this._origRedirectTo;
      if (this._origReLaunch && wx.reLaunch === this._guardReLaunch) wx.reLaunch = this._origReLaunch;
      if (this._origNavigateTo && wx.navigateTo === this._guardNavigateTo) wx.navigateTo = this._origNavigateTo;
      if (this._origSwitchTab && wx.switchTab === this._guardSwitchTab) wx.switchTab = this._origSwitchTab;
      if (this._origNavigateBack && wx.navigateBack === this._guardNavigateBack) wx.navigateBack = this._origNavigateBack;
      this._origRedirectTo = null;
      this._origReLaunch = null;
      this._origNavigateTo = null;
      this._origSwitchTab = null;
      this._origNavigateBack = null;
      this._guardRedirectTo = null;
      this._guardReLaunch = null;
      this._guardNavigateTo = null;
      this._guardSwitchTab = null;
      this._guardNavigateBack = null;
    }

    getBlockedRedirects() {
      return this._blockedRedirects || [];
    }

    isRedirectGuardOn() {
      return !!this._redirectGuard;
    }
  }

  try {
    if (window.nav && typeof window.nav.disableRedirectGuard === 'function') {
      try { window.nav.disableRedirectGuard(); } catch (ignore) {}
    }
    window.nav = new WxTapNavigator();
  } catch (e) {
    console.error('Navigator init failed:', e.message);
    throw e;
  }
})();
