using System.Diagnostics;
using System.Net;
using System.Net.Http.Headers;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;
using Microsoft.Web.WebView2.WinForms;

internal static class Program
{
    private const string Title = "EBO SE 遥控";
    private static readonly string Root = Path.GetFullPath("../../..", AppContext.BaseDirectory);
    private static readonly string Bridge = Path.Combine(Root, "local", "bin", "ebo-win-bridge.exe");
    private static readonly Uri Home = new("http://127.0.0.1:18580/");
    private static readonly string LimitsFile = Path.Combine(Root, "local", "panel-drive-limits.json");

    private sealed record DriveLimits(int Travel, int Pivot, int Steering)
    {
        public static DriveLimits? Parse(string json)
        {
            var limits = JsonSerializer.Deserialize<DriveLimits>(json, JsonSerializerOptions.Web);
            return limits is { Travel: >= 1 and <= 80, Pivot: >= 1 and <= 80, Steering: >= 1 and <= 80 }
                ? limits : null;
        }
    }

    // Keep WebView2 private. Only the three bounded percentages survive a restart.
    private static async Task ConfigureDriveLimitsAsync(Microsoft.Web.WebView2.Core.CoreWebView2 web)
    {
        DriveLimits? saved = null;
        try
        {
            if (File.Exists(LimitsFile)) saved = DriveLimits.Parse(File.ReadAllText(LimitsFile));
        }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException or JsonException) { }
        var seed = JsonSerializer.Serialize(saved, JsonSerializerOptions.Web);
        await web.AddScriptToExecuteOnDocumentCreatedAsync(
            $"if (window === top && location.href === '{Home.AbsoluteUri}') window.eboDesktopLimits = {seed};");
        web.WebMessageReceived += (_, e) =>
        {
            if (e.Source != Home.AbsoluteUri || web.Source != Home.AbsoluteUri) return;
            bool ok = false;
            try
            {
                using var message = JsonDocument.Parse(e.WebMessageAsJson);
                if (message.RootElement.ValueKind != JsonValueKind.Object ||
                    !message.RootElement.TryGetProperty("driveLimits", out var data)) return;
                var limits = DriveLimits.Parse(data.GetRawText());
                if (limits != null)
                {
                    var json = JsonSerializer.Serialize(limits, JsonSerializerOptions.Web);
                    File.WriteAllText(LimitsFile, json);
                    ok = true;
                }
            }
            catch (Exception ex) when (ex is IOException or UnauthorizedAccessException or JsonException) { }
            web.PostWebMessageAsJson(JsonSerializer.Serialize(new { limitsSaved = ok }));
        };
    }

    [STAThread]
    private static int Main(string[] args)
    {
        ApplicationConfiguration.Initialize();
        bool check = args is ["--check"] or ["--check", _];
        string path = check && args.Length == 2 ? args[1] : Path.Combine(Root, "config/bridge_access.json");
        string user, password;
        try
        {
            using var config = JsonDocument.Parse(File.ReadAllText(path));
            user = config.RootElement.GetProperty("web_user").GetString() ?? "";
            password = config.RootElement.GetProperty("web_pass").GetString() ?? "";
            if (string.IsNullOrWhiteSpace(user) || user.Contains(':') || string.IsNullOrWhiteSpace(password))
                throw new InvalidDataException();
        }
        catch (Exception)
        {
            if (!check) MessageBox.Show("找不到有效的网页登录配置. 请检查 config 目录中的 bridge_access.json.", Title);
            return 2;
        }

        using var window = new Form {
            Text = Title, StartPosition = FormStartPosition.CenterScreen,
            Icon = Icon.ExtractAssociatedIcon(Application.ExecutablePath),
            BackColor = Color.FromArgb(12, 17, 26),
            ShowInTaskbar = !check, Opacity = check ? 0 : 1
        };
        // WinForms sizes use physical pixels here, while the panel uses CSS pixels.
        var area = Screen.FromPoint(Cursor.Position).WorkingArea;
        int Px(int value) => (int)Math.Round(value * window.DeviceDpi / 96.0);
        window.MinimumSize = new Size(Px(380), Px(440));
        window.ClientSize = new Size(Math.Min(Px(1600), area.Width - Px(64)),
                                     Math.Min(Px(816), area.Height - Px(96)));
        if (!check) window.WindowState = FormWindowState.Maximized;
        var status = new Label {
            Dock = DockStyle.Fill, ForeColor = Color.White, TextAlign = ContentAlignment.MiddleCenter,
            Text = "正在连接本机 EBO SE…"
        };
        window.Controls.Add(status);
        int exitCode = 1;
        window.Shown += async (_, _) =>
        {
            try
            {
                await ConnectAsync(user, password, check);
                if (window.IsDisposed) return;
                await OpenAsync(window, user, password);
                exitCode = 0;
                status.Visible = false;
            }
            catch (Exception e)
            {
                if (window.IsDisposed) return;
                status.BringToFront();
                exitCode = e is UnauthorizedAccessException ? 3 : 4;
                status.Text = e switch {
                    UnauthorizedAccessException => "网页登录失败. 请检查本机桥接的网页账号和密码.",
                    InvalidOperationException => "无法核实本机 EBO 桥接程序. 请检查端口和安装位置.",
                    _ => "遥控页打开失败. 请检查本机桥接服务和 Edge WebView2."
                };
            }
            finally
            {
                if (check && !window.IsDisposed) window.Close();
            }
        };
        Application.Run(window);
        return exitCode;
    }

    private static async Task ConnectAsync(string user, string password, bool check)
    {
        if (Owner() == 0 && !check)
        {
            using var process = Process.Start(new ProcessStartInfo(Bridge) {
                WorkingDirectory = Root, UseShellExecute = false, CreateNoWindow = true,
                ArgumentList = { "-repo", Root, "-idle-release", "120" }
            });
            for (int i = 0; i < 60 && process?.HasExited == false && Owner() == 0; i++)
                await Task.Delay(200);
        }
        if (Owner() != 1) throw new InvalidOperationException();
        using var http = new HttpClient(new HttpClientHandler { UseProxy = false, AllowAutoRedirect = false }) {
            BaseAddress = Home, Timeout = TimeSpan.FromSeconds(6)
        };
        using var probe = await http.GetAsync("info");
        if (probe.StatusCode != HttpStatusCode.Unauthorized ||
            !probe.Headers.WwwAuthenticate.Any(h => h.Scheme == "Basic" && h.Parameter == "realm=\"EBO SE Bridge\""))
            throw new InvalidOperationException();
        http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Basic",
            Convert.ToBase64String(Encoding.UTF8.GetBytes(user + ":" + password)));
        using var info = await http.GetAsync("info");
        if (info.StatusCode == HttpStatusCode.Unauthorized) throw new UnauthorizedAccessException();
        info.EnsureSuccessStatusCode();
        using var data = JsonDocument.Parse(await info.Content.ReadAsStringAsync());
        if (!check && data.RootElement.GetProperty("paused").GetBoolean())
        {
            using var reconnect = await http.PostAsync("connection/start", null);
            reconnect.EnsureSuccessStatusCode();
        }
    }

    private static async Task OpenAsync(Form window, string user, string password)
    {
        var browser = new WebView2 {
            Dock = DockStyle.Fill,
            CreationProperties = new CoreWebView2CreationProperties {
                UserDataFolder = Path.Combine(Root, "local/runtime/panel-webview"),
                IsInPrivateModeEnabled = true, AdditionalBrowserArguments = "--no-proxy-server"
            }
        };
        window.Controls.Add(browser);
        await browser.EnsureCoreWebView2Async();
        var web = browser.CoreWebView2;
        // WebView2 leaves the host window's chrome and size to the application.
        var previousState = window.WindowState;
        var previousBounds = window.RestoreBounds;
        web.ContainsFullScreenElementChanged += (_, _) =>
        {
            if (window.IsDisposed) return;
            if (web.ContainsFullScreenElement)
            {
                previousState = window.WindowState;
                previousBounds = window.RestoreBounds;
                var screen = Screen.FromControl(window);
                window.WindowState = FormWindowState.Normal;
                window.FormBorderStyle = FormBorderStyle.None;
                window.Bounds = screen.Bounds;
            }
            else
            {
                window.FormBorderStyle = FormBorderStyle.Sizable;
                window.Bounds = previousBounds;
                window.WindowState = previousState;
            }
        };
        web.Settings.IsPasswordAutosaveEnabled = false;
        web.Settings.AreDevToolsEnabled = false;
        web.Settings.AreDefaultContextMenusEnabled = false;
        web.NewWindowRequested += (_, e) => e.Handled = true;
        web.NavigationStarting += (_, e) => e.Cancel = !Home.AbsoluteUri.Equals(e.Uri, StringComparison.Ordinal);
        var loaded = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        bool attempted = false;
        web.BasicAuthenticationRequested += (_, e) =>
        {
            if (attempted || e.Uri != Home.AbsoluteUri || !e.Challenge.StartsWith("Basic ", StringComparison.OrdinalIgnoreCase)
                || Owner() != 1)
            {
                e.Cancel = true;
                loaded.TrySetException(new UnauthorizedAccessException());
                return;
            }
            attempted = true;
            e.Response.UserName = user;
            e.Response.Password = password;
        };
        web.NavigationCompleted += (_, e) =>
        {
            // WebView2 reports the initial 401 before retrying the same navigation with credentials.
            if (e.HttpStatusCode != 401 && (!e.IsSuccess || e.HttpStatusCode != 200))
                loaded.TrySetException(new UnauthorizedAccessException());
        };
        web.WebResourceResponseReceived += (_, e) =>
        {
            // The original page itself polls /info. Verify that its requests are authenticated too.
            if (e.Request.Uri == new Uri(Home, "info").AbsoluteUri && e.Response.StatusCode == 200)
                loaded.TrySetResult();
        };
        await ConfigureDriveLimitsAsync(web);
        web.Navigate(Home.AbsoluteUri);
        await loaded.Task.WaitAsync(TimeSpan.FromSeconds(15));
        browser.BringToFront();
    }

    // Only the installed native bridge may receive the local credentials.
    [DllImport("iphlpapi.dll")]
    private static extern uint GetExtendedTcpTable(IntPtr table, ref int size, bool sort, int family, int kind, int reserved);

    private static int Owner()
    {
        // IPv4 TCP_TABLE_OWNER_PID_LISTENER. Return 0 if free, 1 if trusted, -1 otherwise.
        int size = 0;
        GetExtendedTcpTable(IntPtr.Zero, ref size, false, 2, 3, 0);
        if (size < 4) return -1;
        var table = Marshal.AllocHGlobal(size);
        try
        {
            if (GetExtendedTcpTable(table, ref size, false, 2, 3, 0) != 0) return -1;
            int count = Marshal.ReadInt32(table);
            int result = 0;
            for (int i = 0; i < count; i++)
            {
                IntPtr row = table + 4 + 24 * i;
                if (Marshal.ReadInt32(row, 4) is not (0 or 0x0100007f) ||
                    IPAddress.NetworkToHostOrder(Marshal.ReadInt16(row, 8)) != Home.Port) continue;
                using var process = Process.GetProcessById(Marshal.ReadInt32(row, 20));
                if (!Bridge.Equals(process.MainModule?.FileName, StringComparison.OrdinalIgnoreCase)) return -1;
                result = 1;
            }
            return result;
        }
        catch (Exception) { return -1; }
        finally { Marshal.FreeHGlobal(table); }
    }
}
