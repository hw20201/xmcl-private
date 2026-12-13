import { execFileSync } from 'child_process'
import { ensureDir } from 'fs-extra'
import { join } from 'path'

/** Compile the same native helper for development and packaged launchers. */
export async function buildTailscaleRelay(target: { platform: NodeJS.Platform; arch: string | number }) {
  const targetArch = typeof target.arch === 'number'
    ? ['ia32', 'x64', 'armv7l', 'arm64', 'universal'][target.arch]
    : target.arch
  const goArch = targetArch === 'ia32'
    ? '386'
    : targetArch === 'x64'
      ? 'amd64'
      : targetArch === 'arm64'
        ? 'arm64'
        : undefined
  if (!goArch) throw new Error(`Unsupported Tailscale relay architecture: ${targetArch}`)
  const goOs = target.platform === 'win32'
    ? 'windows'
    : target.platform === 'darwin'
      ? 'darwin'
      : target.platform === 'linux'
        ? 'linux'
        : undefined
  if (!goOs) throw new Error(`Unsupported Tailscale relay platform: ${target.platform}`)

  const appDirectory = join(__dirname, '..')
  const outputDirectory = join(appDirectory, 'build', 'tailscale-relay', `${target.platform}-${targetArch}`)
  await ensureDir(outputDirectory)
  const output = join(outputDirectory, `xmcl-tailscale-relay${goOs === 'windows' ? '.exe' : ''}`)
  execFileSync('go', [
    'build',
    '-trimpath',
    '-buildvcs=false',
    '-ldflags=-s -w',
    '-o', output,
    '.',
  ], {
    cwd: join(appDirectory, 'sidecar', 'tailscale-relay'),
    env: { ...process.env, CGO_ENABLED: '0', GOOS: goOs, GOARCH: goArch },
    stdio: 'inherit',
  })
  return { output, platform: target.platform, arch: targetArch }
}
