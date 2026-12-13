import { contextBridge, ipcRenderer } from 'electron/renderer'
import { tailscaleRelayChannels, type TailscaleRelayStatus, type TailscaleRelayTarget } from '../tailscaleRelay'

const tailscaleRelay = {
  start: (target: TailscaleRelayTarget) =>
    ipcRenderer.invoke(tailscaleRelayChannels.start, target) as Promise<TailscaleRelayStatus>,
  stop: () => ipcRenderer.invoke(tailscaleRelayChannels.stop) as Promise<void>,
  status: () => ipcRenderer.invoke(tailscaleRelayChannels.status) as Promise<TailscaleRelayStatus>,
  openAuth: () => ipcRenderer.invoke(tailscaleRelayChannels.openAuth) as Promise<boolean>,
  reset: () => ipcRenderer.invoke(tailscaleRelayChannels.reset) as Promise<TailscaleRelayStatus>,
  onAuthRequired(listener: (url: string) => void) {
    const handler = (_event: Electron.IpcRendererEvent, url: string) => listener(url)
    ipcRenderer.on(tailscaleRelayChannels.authRequired, handler)
    return () => ipcRenderer.removeListener(tailscaleRelayChannels.authRequired, handler)
  },
  onState(listener: (status: TailscaleRelayStatus) => void) {
    const handler = (_event: Electron.IpcRendererEvent, status: TailscaleRelayStatus) => listener(status)
    ipcRenderer.on(tailscaleRelayChannels.state, handler)
    return () => ipcRenderer.removeListener(tailscaleRelayChannels.state, handler)
  },
}

contextBridge.exposeInMainWorld('tailscaleRelay', tailscaleRelay)
