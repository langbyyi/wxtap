const { app, BrowserWindow } = require('electron')

// 设置中文语言
app.commandLine.appendSwitch('lang', 'zh-CN')

// 查找 devtools://devtools/bundled/inspector.html?ws=127.0.0.1:<端口> 参数
const url = process.argv.slice(1).find((arg) => typeof arg === 'string' && arg.startsWith('devtools://'))
if (!url) {
  console.error('DevTools 地址无效')
  process.exit(1)
}

app.whenReady().then(() => {
  const win = new BrowserWindow({
    width: 1200,
    height: 800,
    title: 'DevTools',
    show: true,
    backgroundColor: '#ffffff',
    webPreferences: {
      nodeIntegration: false,
      contextIsolation: true,
      sandbox: true,
    },
  })

  void win.loadURL(url).catch(() => {})
  win.webContents.on('did-fail-load', (_event, _code, desc, failedURL) => {
    if (failedURL === url) win.setTitle(`DevTools 没有打开：${desc}`)
  })
  win.setMenuBarVisibility(false)

  // Cmd+R / Ctrl+R / F5 = 重新连接（重新加载 URL）
  win.webContents.on('before-input-event', (event, input) => {
    if (input.type !== 'keyDown') return
    if ((input.meta || input.control) && input.key.toLowerCase() === 'r') {
      event.preventDefault()
      void win.loadURL(url).catch(() => {})
    }
    if (input.key === 'F5') {
      event.preventDefault()
      void win.loadURL(url).catch(() => {})
    }
  })

  win.on('closed', () => {
    app.quit()
  })
})

app.on('window-all-closed', () => {
  app.quit()
})
