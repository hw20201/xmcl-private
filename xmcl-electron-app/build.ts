import chalk from 'chalk'
import { execFile } from 'child_process'
import { createHash } from 'crypto'
import { Configuration, Platform, build as electronBuilder } from 'electron-builder'
import { BuildOptions, build as esbuild } from 'esbuild'
import { buildTailscaleRelay } from './build/tailscaleRelay'
import { buildYltpSidecars } from './build/yltpSidecar'
import { createReadStream, createWriteStream, existsSync } from 'fs'
import { copy, emptyDir, ensureDir, ensureFile } from 'fs-extra'
import { chmod, copyFile, readdir, stat, unlink, writeFile } from 'fs/promises'
import path, { join, resolve } from 'path'
import createPrintPlugin from 'plugins/esbuild.print.plugin'
import { createGzip } from 'zlib'
import { pipeline } from 'stream'
import { promisify } from 'util'
import { buildAppInstaller } from './build/appinstaller-builder'
import { config as electronBuilderConfig } from './build/electron-builder.config'
import { resolveKoffiBinary } from './build/koffi'
import esbuildConfig from './esbuild.config'
import { version } from './package.json'
import { privateReleaseConfig, writePrivateDistribution } from './build/privateRelease'

/**
 * @returns Hash string
 */
async function writeHash(algorithm: string, path: string) {
  const hash = createHash(algorithm).setEncoding('hex')
  await promisify(pipeline)(createReadStream(path), hash, createWriteStream(path + '.sha256'))
}

/**
 * Use esbuild to build main process
 *
 * @param target Platform and architecture whose native binaries are copied.
 * Defaults to the host for local (`BUILD_TARGET=none`) builds.
 */
async function buildMain(
  options: BuildOptions,
  slient = false,
  target: { platform: NodeJS.Platform; arch: string | number } = { platform: process.platform, arch: process.arch },
) {
  await buildTailscaleRelay(target)
  await buildYltpSidecars(target)
  await emptyDir(path.join(__dirname, './dist'))
  if (!slient) console.log(chalk.bold.underline('Build main process & preload'))
  const startTime = Date.now()
  if (!slient) options.plugins?.push(createPrintPlugin())
  const out = await esbuild({
    ...options,
    outdir: resolve(__dirname, './dist'),
    entryPoints: [path.join(__dirname, './main/index.ts')],
  })

  if (options.metafile) {
    await writeFile('./meta.json', JSON.stringify(out.metafile, null, 2))
  }
  const targetArch = typeof target.arch === 'number'
    ? ['ia32', 'x64', 'armv7l', 'arm64', 'universal'][target.arch]
    : target.arch
  if (!targetArch || targetArch === 'universal') throw new Error(`Unsupported native target architecture: ${target.arch}`)
  if (target.platform === 'win32') {
    const msalRuntimeDir = path.dirname(require.resolve('@azure/msal-node-runtime/package.json'))
    const runtime = targetArch === 'x64'
      ? { directory: 'x64', dll: 'msalruntime.dll' }
      : targetArch === 'ia32'
        ? { directory: 'x86', dll: 'msalruntime_x86.dll' }
        : undefined
    if (!runtime) throw new Error(`Unsupported MSAL runtime architecture: ${target.arch}`)
    const source = join(msalRuntimeDir, 'dist', 'windows', runtime.directory)
    await Promise.all([
      copyFile(join(source, 'msal-node-runtime.node'), join(__dirname, 'dist', `msal-node-runtime-${targetArch}.node`)),
      copyFile(join(source, runtime.dll), join(__dirname, 'dist', `msalruntime-${targetArch}.dll`)),
    ])
  }
  const koffiPlatform = target.platform
  await copyFile(await resolveKoffiBinary(koffiPlatform, targetArch), join(__dirname, 'dist', 'koffi.node'))
  const time = ((Date.now() - startTime) / 1000).toFixed(2)
  if (!slient) console.log(`Build completed in ${time}s.`)
  await copy(path.join(__dirname, '../xmcl-keystone-ui/dist'), path.join(__dirname, './dist/renderer'))
  if (!slient) console.log('\n')
  return time
}

/**
 * Use electron builder to build your app to installer, zip, or etc.
 *
 * @param config The electron builder config
 * @param dir Use dir mode to build
 */
async function buildElectron(config: Configuration, dir: boolean) {
  console.log(chalk.bold.underline('Build electron'))
  const start = Date.now()
  const files = await electronBuilder({
    // electron-builder's `CliOptions` extends `PublishOptions` from
    // `electron-publish`, but that import fails to resolve under pnpm's
    // strict isolation (electron-builder doesn't declare it as a dep),
    // so TS erases `publish` from the type. Cast to keep the option.
    publish: 'never',
    config,
    ...(dir ? {
      dir: true,
      x64: true,
      arm64: process.platform !== 'win32'
    } : {}),
  } as Parameters<typeof electronBuilder>[0])

  for (const file of files) {
    const fstat = await stat(file)
    console.log(
      `${chalk.gray('[write]')} ${chalk.yellow(file)} ${(
        fstat.size /
        1024 /
        1024
      ).toFixed(2)}mb`,
    )
  }

  for (const file of files) {
    if (!file.endsWith('.blockmap')) {
      await writeHash('sha256', file)
    }
  }

  console.log(
    `Build completed in ${((Date.now() - start) / 1000).toFixed(2)}s.`,
  )
}

const archNames = ['ia32', 'x64', 'armv7l', 'arm64', 'universal'] as const

/**
 * Resolve the directory of an installed dependency. `package.json` is not
 * always listed in the package exports, so walk up from the entry point.
 */
function resolvePackageDir(name: string) {
  let dir = path.dirname(require.resolve(name))
  while (dir !== path.dirname(dir) && !existsSync(path.join(dir, 'package.json'))) {
    dir = path.dirname(dir)
  }
  return dir
}

/**
 * Install the official node-datachannel N-API prebuild matching the target.
 *
 * electron-rebuild cannot cross-build this package, so a multi-arch build
 * used to embed the host binary in every package (x86_64 inside the arm64
 * asar). N-API is ABI stable and the release assets are per platform/arch, so
 * fetching the matching prebuild is correct and much cheaper than compiling.
 */
async function installNodeDataChannel(platform: string, arch: string) {
  if (arch === 'universal') return
  const packageDir = resolvePackageDir('node-datachannel')
  const prebuildInstall = require.resolve('prebuild-install/bin.js', { paths: [packageDir] })
  // node-datachannel names the 32-bit x86 and arm assets differently.
  const prebuildArch = arch === 'ia32' ? 'x86' : arch === 'armv7l' ? 'arm' : arch
  await new Promise<void>((resolvePromise, rejectPromise) => {
    execFile(process.execPath, [prebuildInstall, '-r', 'napi'], {
      cwd: packageDir,
      env: {
        ...process.env,
        npm_config_arch: prebuildArch,
        npm_config_platform: platform,
      },
    }, (error, stdout, stderr) => {
      if (error) {
        rejectPromise(new Error(`Failed to install the node-datachannel prebuild for ${platform}-${prebuildArch}: ${stderr || stdout || error.message}`))
      } else {
        resolvePromise()
      }
    })
  })
  console.log(`  ${chalk.blue('•')} installed node-datachannel prebuild ${chalk.blue('platform')}=${platform} ${chalk.blue('arch')}=${prebuildArch}`)
}

async function start() {
  if (process.env.BUILD_TARGET === 'none') {
    await buildMain(esbuildConfig)
    return
  }
  const privateBuild = process.env.XMCL_PRIVATE_BUILD === '1'
  const dir = !privateBuild && !(process.env.BUILD_TARGET || (process.env.RELEASE === 'true'))
  const config: Configuration = {
    ...(privateBuild ? privateReleaseConfig(electronBuilderConfig) : electronBuilderConfig),
    async beforeBuild(context) {
      const targetArch = typeof context.arch === 'number' ? archNames[context.arch] : context.arch
      await installNodeDataChannel(context.platform.nodeName, targetArch)
      const time = await buildMain({ ...esbuildConfig, metafile: true }, true, {
        platform: context.platform.nodeName,
        arch: context.arch,
      })
      console.log(`  ${chalk.blue('•')} compiled main process & preload in ${chalk.blue('time')}=${time}s`)
    },
    async afterPack(context) {
      const targetArch = context.arch === 0
        ? 'ia32'
        : context.arch === 1
          ? 'x64'
          : context.arch === 3
            ? 'arm64'
            : undefined
      if (!targetArch) throw new Error(`Unsupported Tailscale relay architecture: ${context.arch}`)
      const targetPlatform = context.packager.platform.nodeName
      const executableName = `xmcl-tailscale-relay${targetPlatform === 'win32' ? '.exe' : ''}`
      const relaySource = join(__dirname, 'build', 'tailscale-relay', `${targetPlatform}-${targetArch}`, executableName)
      const resourcesDirectory = context.packager.getResourcesDir(context.appOutDir)
      const relayDestinationDirectory = join(resourcesDirectory, 'tailscale-relay')
      await ensureDir(relayDestinationDirectory)
      const relayDestination = join(relayDestinationDirectory, executableName)
      await copyFile(relaySource, relayDestination)
      if (targetPlatform !== 'win32') await chmod(relayDestination, 0o755)
      console.log(`  ${chalk.blue('•')} copied Tailscale relay ${chalk.blue('target')}=${targetPlatform}-${targetArch}`)
      const yltpTargets = privateBuild
        ? ['win32-x64', 'linux-x64', 'linux-arm64']
        : [`${targetPlatform}-${targetArch}`]
      for (const yltpTarget of yltpTargets) {
        const yltpName = `xmcl-yltp${yltpTarget.startsWith('win32-') ? '.exe' : ''}`
        const yltpSource = join(__dirname, 'build', 'yltp', yltpTarget, yltpName)
        if (!existsSync(yltpSource)) throw new Error(`Missing YLTP helper for ${yltpTarget}`)
        const yltpDestinationDirectory = join(resourcesDirectory, 'yltp', yltpTarget)
        await ensureDir(yltpDestinationDirectory)
        const yltpDestination = join(yltpDestinationDirectory, yltpName)
        await copyFile(yltpSource, yltpDestination)
        if (!yltpTarget.startsWith('win32-')) await chmod(yltpDestination, 0o755)
        if (process.env.XMCL_WINDOWS_SIGNING === '1' && yltpTarget.startsWith('win32-')) {
          if (!('signIf' in context.packager) || typeof context.packager.signIf !== 'function') {
            throw new Error('The Windows packager cannot sign the bundled YLTP helper')
          }
          await context.packager.signIf(yltpDestination)
        }
      }
      if (privateBuild) {
        if (process.env.XMCL_WINDOWS_SIGNING === '1' && targetPlatform === 'win32') {
          // The relay is added by this hook, after extraResources signing has run.
          if (!('signIf' in context.packager) || typeof context.packager.signIf !== 'function') {
            throw new Error('The Windows packager cannot sign the bundled relay')
          }
          await context.packager.signIf(relayDestination)
        }
        await writePrivateDistribution(resourcesDirectory, __dirname)
        // Private releases ship complete packages, including Chromium notices.
        // Never export an ASAR-only update without its matching native relay.
        return
      }

      const chromiumLicense = join(context.appOutDir, 'LICENSES.chromium.html')
      if (existsSync(chromiumLicense)) {
        await unlink(chromiumLicense)
        console.log(`  ${chalk.blue('•')} removed Chromium license ${chalk.blue('path')}=${chromiumLicense}`)
      }

      const suffix = context.arch === 3 ? '-arm64' : context.arch === 0 ? '-ia32' : ''
      const platformName = (process.platform === 'win32' ? 'win' : process.platform === 'darwin' ? 'mac' : 'linux') + suffix

      const dest = `build/output/app-${version}-${platformName}.asar`
      const gzipDest = dest + '.gz'
      let src = join(context.appOutDir, 'resources/app.asar')
      if (!existsSync(src)) {
        src = join(context.appOutDir, `${context.packager.appInfo.productFilename}.app/Contents/Resources/app.asar`)
        console.log(`  ${chalk.yellow('•')} fallback to ${chalk.yellow('Resources/app.asar')} for ${chalk.yellow('resources/app.asar')} not found`)
      }
      await copyFile(src, dest)
      await writeHash('sha256', dest)
      await promisify(pipeline)(createReadStream(dest), createGzip(), createWriteStream(gzipDest))
      console.log(`  ${chalk.blue('•')} prepare asar with checksum ${chalk.blue('from')}=${src} ${chalk.blue('to')}=${dest}`)

      // Pin the exact Electron version used for this build. The release
      // pipeline reads this to tag the `@xmcl/app` npm package, so the
      // portable script installer knows which Electron prebuilt to fetch from
      // the mirror. Same value across platforms/arches, so overwriting is fine.
      await writeFile('build/output/manifest.json', JSON.stringify({
        version,
        electron: context.packager.info.framework.version,
      }, null, 2))
    },
    async artifactBuildStarted(context) {
      if (context.targetPresentableName.toLowerCase() === 'appx') {
        console.log(`  ${chalk.blue('•')} copy appx icons`)
        const files = await readdir(path.join(__dirname, './icons'))
        const storeFiles = files.filter(f => f.endsWith('.png') &&
          !f.endsWith('256x256.png') &&
          !f.endsWith('tray.png'))
          .map((f) => [
            path.join(__dirname, 'icons', f),
            path.join(__dirname, 'build', 'appx', f.substring(f.indexOf('@') + 1)),
          ] as const)
        await Promise.all(storeFiles.map(v => ensureFile(v[1]).then(() => copyFile(v[0], v[1]))))
      }
    },
    async artifactBuildCompleted(context) {
      if (!context.arch) return
      if (context.target && context.target.name === 'appx') {
        await buildAppInstaller(version, path.join(__dirname, './build/output/xmcl.appinstaller'), electronBuilderConfig.appx!.publisher!)
      }
    },
  }

  await buildElectron(config, dir)
  process.exit(0)
}

start().catch((e) => {
  console.error(chalk.red(e.toString()))
  process.exit(1)
})
