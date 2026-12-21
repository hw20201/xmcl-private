import { contextBridge, ipcRenderer } from 'electron/renderer'
import { yltpRelayChannels, type YltpRelayStatus, type YltpRelayTarget } from '../yltpRelay'

const yltpRelay = {
  start: (target: YltpRelayTarget) =>
    ipcRenderer.invoke(yltpRelayChannels.start, target) as Promise<YltpRelayStatus>,
  stop: () => ipcRenderer.invoke(yltpRelayChannels.stop) as Promise<void>,
  status: () => ipcRenderer.invoke(yltpRelayChannels.status) as Promise<YltpRelayStatus>,
  forgetKey: () => ipcRenderer.invoke(yltpRelayChannels.forgetKey) as Promise<void>,
  onState(listener: (status: YltpRelayStatus) => void) {
    const handler = (_event: Electron.IpcRendererEvent, status: YltpRelayStatus) => listener(status)
    ipcRenderer.on(yltpRelayChannels.state, handler)
    return () => ipcRenderer.removeListener(yltpRelayChannels.state, handler)
  },
}

contextBridge.exposeInMainWorld('yltpRelay', yltpRelay)
