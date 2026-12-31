#!/bin/bash

red='\033[0;31m'
green='\033[0;32m'
blue='\033[0;34m'
yellow='\033[0;33m'
plain='\033[0m'
nc='\033[0m'

# --- i18n: menu language (en / zh) -------------------------------------------
# Language is chosen from the main menu (option 30) and persisted to a small
# file. Lookup order: $XUI_LANG, then /etc/x-ui/.menu-lang, then the
# ~/.x-ui-menu-lang fallback written when /etc/x-ui is not writable.
# The main menu, all submenus, prompts and status lines are translated
# through t()/tf() dictionary lookups that fall back to the English source
# string, so adding a language is just adding another dictionary below.
# Note: phrases matched against external command / panel binary output
# (grep/awk/case patterns) intentionally stay in English.
XUI_LANG_FILE="${XUI_LANG_FILE:-/etc/x-ui/.menu-lang}"
if [[ -n "${XUI_LANG:-}" ]]; then
    xui_lang="${XUI_LANG}"
elif [[ -r "${XUI_LANG_FILE}" ]]; then
    xui_lang="$(cat "${XUI_LANG_FILE}" 2>/dev/null)"
elif [[ -n "${HOME:-}" && -r "${HOME}/.x-ui-menu-lang" ]]; then
    xui_lang="$(cat "${HOME}/.x-ui-menu-lang" 2>/dev/null)"
else
    xui_lang="en"
fi
declare -A _xui_i18n_zh=(
    ["3X-UI Panel Management Script"]="3X-UI 面板管理脚本"
    ["Exit Script"]="退出脚本"
    ["Install"]="安装"
    ["Update"]="更新"
    ["Update to Dev Channel (latest commit)"]="更新到开发版（最新提交）"
    ["Update Menu"]="更新菜单脚本"
    ["Legacy Version"]="旧版本"
    ["Uninstall"]="卸载"
    ["Reset Username & Password"]="重置用户名和密码"
    ["Reset Web Base Path"]="重置面板访问路径"
    ["Reset Settings"]="重置全部设置"
    ["Change Port"]="修改面板端口"
    ["View Current Settings"]="查看当前设置"
    ["Start"]="启动面板"
    ["Stop"]="停止面板"
    ["Restart"]="重启面板"
    ["Restart Xray"]="重启 Xray"
    ["Check Status"]="查看状态"
    ["Logs Management"]="日志管理"
    ["Enable Autostart"]="启用开机自启"
    ["Disable Autostart"]="禁用开机自启"
    ["SSL Certificate Management"]="SSL 证书管理"
    ["Cloudflare SSL Certificate"]="Cloudflare SSL 证书"
    ["IP Limit Management"]="IP 限制管理"
    ["Firewall Management"]="防火墙管理"
    ["SSH Port Forwarding Management"]="SSH 端口转发管理"
    ["PostgreSQL Management"]="PostgreSQL 管理"
    ["Enable BBR"]="开启 BBR"
    ["Update Geo Files"]="更新 Geo 数据文件"
    ["Speedtest by Ookla"]="Ookla 测速"
    ["Librespeed"]="Librespeed 测速"
    ["Language / 语言"]="语言 / Language"
    ["Please enter your selection [0-30]: "]="请输入选项 [0-30]: "
    ["Please enter the correct number [0-30]"]="请输入正确的数字 [0-30]"
    ["Press enter to return to the main menu: "]="按回车返回主菜单: "
    ["Panel state:"]="面板状态:"
    ["Running"]="运行中"
    ["Not Running"]="未运行"
    ["Not Installed"]="未安装"
    ["Start automatically:"]="开机自启:"
    ["Managed by Docker"]="由 Docker 管理"
    ["Yes"]="是"
    ["No"]="否"
    ["xray state:"]="xray 状态:"
    ["Select language / 选择语言"]="选择语言 / Select language"
    ["Language set to Simplified Chinese"]="语言已切换为简体中文"
    ["ERROR: You must be root to run this script! \\n"]="错误：必须以 root 身份运行此脚本！\\n"
    ["Failed to check the system OS, please contact the author!"]="检测系统 OS 失败，请联系作者！"
    ["The OS release is: %s"]="系统版本为：%s"
    ["This panel runs from a Docker image and cannot be updated in place."]="此面板通过 Docker 镜像运行，无法原地更新。"
    ["Update the image and recreate the container on the host:"]="请在宿主机上更新镜像并重建容器："
    ["or, if you build the image from the repository:"]="或者，如果您从仓库构建镜像："
    ["Cancelled"]="已取消"
    ["Update is complete, Panel has automatically restarted "]="更新完成，面板已自动重启 "
    ["Dev update is complete, Panel has automatically restarted "]="开发版更新完成，面板已自动重启 "
    ["${yellow}No x-ui.sh published for the installed version (%s), using main${plain}"]="${yellow}已安装版本（%s）没有发布 x-ui.sh，改用 main${plain}"
    ["${yellow}Updating Menu${plain}"]="${yellow}正在更新菜单${plain}"
    ["${green}Update successful. The panel has automatically restarted.${plain}"]="${green}更新成功，面板已自动重启。${plain}"
    ["${red}Failed to update the menu.${plain}"]="${red}菜单更新失败。${plain}"
    ["Enter the panel version (like 2.4.0):"]="请输入面板版本（如 2.4.0）："
    ["Panel version cannot be empty. Exiting."]="面板版本不能为空，正在退出。"
    ["${red}Invalid panel version format: %s${plain}"]="${red}面板版本格式无效：%s${plain}"
    ["Downloading and installing panel version %s..."]="正在下载并安装面板版本 %s..."
    ["Remove PostgreSQL maintenance with its host installer before uninstalling x-ui."]="卸载 x-ui 前，请先用其宿主机安装程序移除 PostgreSQL 维护组件。"
    ["Uninstalled Successfully.\\n"]="卸载成功。\\n"
    ["If you need to install this panel again, you can use below command:"]="如需重新安装此面板，可使用以下命令："
    ["Two factor authentication has been disabled."]="双因素认证已禁用。"
    ["Panel login username has been reset to: ${green} %s ${plain}"]="面板登录用户名已重置为：${green} %s ${plain}"
    ["Panel login password has been reset to: ${green} %s ${plain}"]="面板登录密码已重置为：${green} %s ${plain}"
    ["${green} Please use the new login username and password to access the X-UI panel. Also remember them! ${plain}"]="${green} 请使用新的登录用户名和密码访问 X-UI 面板，并妥善记住！ ${plain}"
    ["${yellow}Resetting Web Base Path${plain}"]="${yellow}正在重置 Web 基础路径${plain}"
    ["${yellow}Fail2ban is not installed, so there is no service status to show. Install it first with option 1.${plain}"]="${yellow}Fail2ban 尚未安装，没有服务状态可查看。请先用选项 1 安装。${plain}"
    ["${yellow}Fail2ban log file not found. Install and start Fail2ban first with option 1.${plain}"]="${yellow}未找到 Fail2ban 日志文件。请先用选项 1 安装并启动 Fail2ban。${plain}"
    ["${yellow}Fail2ban is not installed, so it cannot be restarted. Install it first with option 1.${plain}"]="${yellow}Fail2ban 尚未安装，无法重启。请先用选项 1 安装。${plain}"
    ["${yellow}ufw is not installed. Install the firewall first (option 1).${plain}"]="${yellow}ufw 尚未安装。请先用选项 1 安装防火墙。${plain}"
    ["${yellow}Fail2ban is not installed, so this action is unavailable. Install it first with option 1.${plain}"]="${yellow}Fail2ban 尚未安装，此操作不可用。请先用选项 1 安装。${plain}"
    ["${red}Invalid port. Please enter a number between 1 and 65535.${plain}"]="${red}端口无效，请输入 1 到 65535 之间的数字。${plain}"
    ["${red}Ban duration is too large. Please enter minutes between 1 and 525600.${plain}"]="${red}封禁时长过大，请输入 1 到 525600 分钟。${plain}"
    ["Domain name and Cloudflare credentials cannot be empty."]="域名和 Cloudflare 凭据不能为空。"
    ["Invalid domain format. Please enter a valid domain name."]="域名格式无效，请输入有效的域名。"
    ["acme.sh is not installed, so the certificate cannot be renewed."]="acme.sh 尚未安装，无法续期证书。"
    ["Certificate renewal failed for domain: %s"]="域名 %s 的证书续期失败"
    ["Speedtest is still unavailable after installation. Please install it manually."]="安装后 Speedtest 仍不可用，请手动安装。"
    ["Note: Speedtest is a third-party tool; its interface and first-run license prompt are in English."]="注意：Speedtest 是第三方工具，其界面和首次运行的许可确认是英文。"
    ["Note: LibreSpeed is a third-party tool; its interface is in English."]="注意：LibreSpeed 是第三方工具，其界面是英文。"
    ["journalctl is not available on this system, so panel logs cannot be shown here."]="此系统没有 journalctl，无法在此查看面板日志。"
    ["x-ui panel binary not found. Install the panel first."]="未找到 x-ui 面板程序，请先安装面板。"
    ["Could not link the PostgreSQL client tools into /usr/local/bin."]="无法将 PostgreSQL 客户端工具链接到 /usr/local/bin。"
    ["Note: the install/update script output below is in English."]="注意：下方安装/更新脚本的输出是英文。"
    ["Enable the firewall now? Existing SSH connections may be affected if SSH is not allowed."]="现在启用防火墙吗？如果未放行 SSH，现有 SSH 连接可能受影响。"
    ["Delete the selected firewall rules?"]="删除所选防火墙规则吗？"
    ["Panel service status (systemd output below is in English):"]="面板服务状态（下方 systemd 输出为英文）："
    ["Failed to reset username and password."]="重置用户名和密码失败。"
    ["Failed to reset panel settings."]="重置面板设置失败。"
    ["Failed to clear logs."]="清除日志失败。"
    ["ufw could not be installed. Please install it manually."]="ufw 安装失败，请手动安装。"
    ["Error: Port numbers must be between 1 and 65535, and ranges must not be reversed."]="错误：端口号必须在 1 到 65535 之间，范围不能反转。"
    ["Operation canceled."]="操作已取消。"
    ["Please answer yes or no (Enter defaults to No)."]="请回答 yes 或 no（回车默认为 No）。"
    ["Choose Web Base Path configuration:"]="请选择 Web 访问路径配置方式："
    ["1. Generate a random Web Base Path"]="1. 生成随机 Web 访问路径"
    ["2. Set a custom Web Base Path"]="2. 设置自定义 Web 访问路径"
    ["0. Cancel"]="0. 取消"
    ["Failed to generate a random Web Base Path."]="生成随机 Web 访问路径失败。"
    ["Invalid Web Base Path. Use letters, digits, hyphens or underscores in nonempty segments separated by single slashes."]="Web 访问路径无效。只能使用字母、数字、连字符或下划线，段与段之间用单个斜杠分隔且不能为空。"
    ["Invalid selection. Choose 0, 1 or 2."]="选择无效，请输入 0、1 或 2。"
    ["Failed to read the current Web Base Path; no settings changed."]="读取当前 Web 访问路径失败，未修改任何设置。"
    ["No change is necessary; this Web Base Path is already configured."]="无需修改，该 Web 访问路径已经是当前配置。"
    ["Failed to update the Web Base Path; the panel was not restarted."]="更新 Web 访问路径失败，面板未重启。"
    ["Could not verify the saved Web Base Path; the panel was not restarted."]="无法验证保存的 Web 访问路径，面板未重启。"
    ["Web Base Path updated successfully."]="Web 访问路径更新成功。"
    ["Are you sure you want to change the web base path?"]="确定要修改 Web 访问路径吗？"
    ["${yellow}Operation canceled.${plain}"]="${yellow}操作已取消。${plain}"
    ["Your Web Base Path will be: ${green}%s${plain}"]="您的 Web 基础路径将设为：${green}%s${plain}"
    ["${green}Please use %s to access the panel.${plain}"]="${green}请使用 %s 访问面板。${plain}"
    ["All panel settings have been reset to default."]="所有面板设置已重置为默认值。"
    ["Invalid IPv4 address. Please try again."]="IPv4 地址无效，请重试。"
    ["No server IP was given."]="未提供服务器 IP。"
    ["get current settings error, please check logs"]="获取当前设置出错，请查看日志"
    ["${green}Database: PostgreSQL — %s${plain}"]="${green}数据库：PostgreSQL — %s${plain}"
    ["${green}Database: SQLite (/etc/x-ui/x-ui.db)${plain}"]="${green}数据库：SQLite (/etc/x-ui/x-ui.db)${plain}"
    ["${yellow}Could not auto-detect server IP from any provider.${plain}"]="${yellow}无法从任何服务商自动检测服务器 IP。${plain}"
    ["${green}Access URL: https://%s:%s%s${plain}"]="${green}访问 URL：https://%s:%s%s${plain}"
    ["${red}⚠ WARNING: No SSL certificate configured!${plain}"]="${red}⚠ 警告：未配置 SSL 证书！${plain}"
    ["${yellow}You can get a Let's Encrypt certificate for your IP address (valid ~6 days, auto-renews).${plain}"]="${yellow}您可以为 IP 地址申请 Let's Encrypt 证书（有效期约 6 天，自动续期）。${plain}"
    ["IP certificate setup failed."]="IP 证书设置失败。"
    ["${yellow}You can try again via main menu option 20 (SSL Certificate Management).${plain}"]="${yellow}可通过主菜单选项 20（SSL 证书管理）重试。${plain}"
    ["${yellow}Access URL: http://%s:%s%s${plain}"]="${yellow}访问 URL：http://%s:%s%s${plain}"
    ["${yellow}For security, please configure SSL certificate using main menu option 20 (SSL Certificate Management)${plain}"]="${yellow}为安全起见，请通过主菜单选项 20（SSL 证书管理）配置 SSL 证书${plain}"
    ["Enter port number[1-65535]: "]="请输入端口号[1-65535]: "
    ["The port was not changed."]="端口未更改。"
    ["The port is set, Please restart the panel now, and use the new port ${green}%s${plain} to access web panel"]="端口已设置，请立即重启面板，并使用新端口 ${green}%s${plain} 访问 Web 面板"
    ["Panel is running, No need to start again, If you need to restart, please select restart"]="面板正在运行，无需重复启动；如需重启，请选择重启"
    ["Panel process is not running inside this container."]="面板进程未在此容器内运行。"
    ["In Docker the panel is the container's main process. Restart the container to bring it back up:"]="在 Docker 中，面板是容器的主进程。请重启容器以恢复运行："
    ["x-ui Started Successfully"]="x-ui 启动成功"
    ["panel Failed to start, Probably because it takes longer than two seconds to start, Please check the log information later"]="面板启动失败，可能是启动耗时超过两秒，请稍后查看日志"
    ["Panel stopped, No need to stop again!"]="面板已停止，无需重复停止！"
    ["In Docker the panel runs as the container's main process."]="在 Docker 中，面板作为容器的主进程运行。"
    ["To stop it, stop the container from the host:"]="如需停止，请在宿主机上停止容器："
    ["x-ui and xray stopped successfully"]="x-ui 和 xray 已成功停止"
    ["Panel stop failed, Probably because the stop time exceeds two seconds, Please check the log information later"]="面板停止失败，可能是停止耗时超过两秒，请稍后查看日志"
    ["Restart signal sent to the panel and xray-core."]="已向面板和 xray-core 发送重启信号。"
    ["Could not find the running panel process to signal."]="找不到正在运行的面板进程，无法发送信号。"
    ["x-ui and xray Restarted successfully"]="x-ui 和 xray 重启成功"
    ["Panel restart failed, Please check the log information later"]="面板重启失败，请稍后查看日志"
    ["Panel restart failed, Probably because it takes longer than two seconds to start, Please check the log information later"]="面板重启失败，可能是启动耗时超过两秒，请稍后查看日志"
    ["xray-core Restart signal sent successfully, Please check the log information to confirm whether xray restarted successfully"]="xray-core 重启信号已成功发送，请查看日志确认 xray 是否重启成功"
    ["Autostart is controlled by the Docker restart policy (e.g. 'restart: unless-stopped' in docker-compose.yml)."]="开机自启由 Docker 重启策略控制（例如 docker-compose.yml 中的 'restart: unless-stopped'）。"
    ["There is no service to enable inside the container."]="容器内没有可启用的服务。"
    ["x-ui Set to boot automatically on startup successfully"]="x-ui 已成功设为开机自启"
    ["x-ui Failed to set Autostart"]="x-ui 设置开机自启失败"
    ["Set 'restart: no' for the container on the host to disable autostart."]="在宿主机上将容器的重启策略设为 'restart: no' 以禁用开机自启。"
    ["x-ui Autostart Cancelled successfully"]="x-ui 已成功取消开机自启"
    ["x-ui Failed to cancel autostart"]="x-ui 取消开机自启失败"
    ["${green}\\t1.${plain} Debug Log"]="${green}\\t1.${plain} 调试日志"
    ["${green}\\t0.${plain} Back to Main Menu"]="${green}\\t0.${plain} 返回主菜单"
    ["${red}Invalid option. Please select a valid number.${plain}\\n"]="${red}选项无效，请选择有效的数字。${plain}\\n"
    ["${green}\\t2.${plain} Clear All logs"]="${green}\\t2.${plain} 清除所有日志"
    ["All Logs cleared."]="所有日志已清除。"
    ["${green}\\t1.${plain} Enable BBR"]="${green}\\t1.${plain} 启用 BBR"
    ["${green}\\t2.${plain} Disable BBR"]="${green}\\t2.${plain} 禁用 BBR"
    ["${yellow}BBR is not currently enabled.${plain}"]="${yellow}BBR 当前未启用。${plain}"
    ["${green}BBR has been replaced with CUBIC successfully.${plain}"]="${green}BBR 已成功替换为 CUBIC。${plain}"
    ["${red}Failed to replace BBR with CUBIC. Please check your system configuration.${plain}"]="${red}将 BBR 替换为 CUBIC 失败，请检查系统配置。${plain}"
    ["${green}BBR is already enabled!${plain}"]="${green}BBR 已经启用！${plain}"
    ["${green}BBR has been enabled successfully.${plain}"]="${green}BBR 已成功启用。${plain}"
    ["${red}Failed to enable BBR. Please check your system configuration.${plain}"]="${red}启用 BBR 失败，请检查系统配置。${plain}"
    ["Upgrade script succeeded, Please rerun the script"]="脚本升级成功，请重新运行脚本"
    ["Failed to download script, Please check whether the machine can connect Github"]="脚本下载失败，请检查本机能否连接 GitHub"
    ["Panel installed, Please do not reinstall"]="面板已安装，请勿重复安装"
    ["Please install the panel first"]="请先安装面板"
    ["xray state: ${red}Not Running${plain}"]="xray 状态：${red}未运行${plain}"
    ["mtproto inbound %s (%s): ${green}Running${plain}"]="mtproto 入站 %s (%s)：${green}运行中${plain}"
    ["mtproto inbound %s (%s): ${red}Not Running${plain}"]="mtproto 入站 %s (%s)：${red}未运行${plain}"
    ["${green}\\t1.${plain} ${green}Install${plain} Firewall"]="${green}\\t1.${plain} ${green}安装${plain} 防火墙"
    ["${green}\\t2.${plain} Port List [numbered]"]="${green}\\t2.${plain} 端口列表 [带编号]"
    ["${green}\\t3.${plain} ${green}Open${plain} Ports"]="${green}\\t3.${plain} ${green}打开${plain}端口"
    ["${green}\\t4.${plain} ${red}Delete${plain} Ports from List"]="${green}\\t4.${plain} ${red}删除${plain}列表中的端口"
    ["${green}\\t5.${plain} ${green}Enable${plain} Firewall"]="${green}\\t5.${plain} ${green}启用${plain}防火墙"
    ["${green}\\t6.${plain} ${red}Disable${plain} Firewall"]="${green}\\t6.${plain} ${red}禁用${plain}防火墙"
    ["${green}\\t7.${plain} Firewall Status"]="${green}\\t7.${plain} 防火墙状态"
    ["${green}\\t8.${plain} Allow/Block Ping (ICMP)"]="${green}\\t8.${plain} 允许/屏蔽 Ping (ICMP)"
    ["ufw firewall is not installed. Installing now..."]="未安装 ufw 防火墙，正在安装..."
    ["ufw firewall is already installed"]="ufw 防火墙已安装"
    ["Firewall is already active"]="防火墙已启用"
    ["Activating firewall..."]="正在启用防火墙..."
    ["Error: Invalid input. Please enter a comma-separated list of ports or a range of ports (e.g. 80,443,2053 or 400-500)."]="错误：输入无效。请输入以逗号分隔的端口列表或端口范围（例如 80,443,2053 或 400-500）。"
    ["Opened the specified ports:"]="已打开指定的端口："
    ["Current UFW rules:"]="当前 UFW 规则："
    ["Do you want to delete rules by:"]="要按什么方式删除规则："
    ["1) Rule numbers"]="1) 规则编号"
    ["2) Ports"]="2) 端口"
    ["Error: Invalid input. Please enter a comma-separated list of rule numbers."]="错误：输入无效。请输入以逗号分隔的规则编号列表。"
    ["Failed to delete rule number %s"]="删除规则编号 %s 失败"
    ["Selected rules have been deleted."]="已删除所选规则。"
    ["Deleted the specified ports:"]="已删除指定的端口："
    ["${red}Error:${plain} Invalid choice. Please enter 1 or 2."]="${red}错误：${plain}选择无效。请输入 1 或 2。"
    ["ufw is not installed. Install the firewall first (option 1)."]="未安装 ufw。请先安装防火墙（选项 1）。"
    ["No echo-request rule found in %s/before.rules, so it was left unchanged."]="在 %s/before.rules 中未找到 echo-request 规则，因此未做修改。"
    ["The server currently answers ping."]="服务器当前会响应 ping。"
    ["The server currently ignores ping."]="服务器当前会忽略 ping。"
    ["Could not update the echo-request rule in %s/%s."]="无法更新 %s/%s 中的 echo-request 规则。"
    ["ufw reload failed. The rules files are updated, but the running firewall still uses the old rule."]="ufw reload 失败。规则文件已更新，但运行中的防火墙仍在使用旧规则。"
    ["The firewall is not active, so the change applies once it is enabled."]="防火墙未启用，因此该更改将在启用后生效。"
    ["Ping is now blocked."]="Ping 现已屏蔽。"
    ["Ping is now allowed."]="Ping 现已允许。"
    ["${red}update_geofiles: unknown dataset '%s'${plain}"]="${red}update_geofiles：未知的数据集 '%s'${plain}"
    ["${red}%s.dat: download failed${plain}"]="${red}%s.dat：下载失败${plain}"
    ["%s.dat: already up to date"]="%s.dat：已是最新版本"
    ["${red}%s.dat: downloaded file is empty${plain}"]="${red}%s.dat：下载的文件为空${plain}"
    ["${red}%s.dat: failed to install${plain}"]="${red}%s.dat：安装失败${plain}"
    ["${green}%s.dat: updated${plain}"]="${green}%s.dat：已更新${plain}"
    ["${red}Some %s could not be updated. Check the errors above.${plain}"]="${red}部分 %s 无法更新。请查看上方错误。${plain}"
    ["${green}%s have been updated successfully!${plain}"]="${green}%s 已成功更新！${plain}"
    ["${green}%s are already up to date, restart is not needed.${plain}"]="${green}%s 已是最新版本，无需重启。${plain}"
    ["${green}\\t1.${plain} Loyalsoldier (geoip.dat, geosite.dat)"]="${green}\\t1.${plain} Loyalsoldier (geoip.dat, geosite.dat)"
    ["${green}\\t2.${plain} FDeghy (geoip_IR.dat, geosite_IR.dat)"]="${green}\\t2.${plain} FDeghy (geoip_IR.dat, geosite_IR.dat)"
    ["${green}\\t3.${plain} runetfreedom (geoip_RU.dat, geosite_RU.dat)"]="${green}\\t3.${plain} runetfreedom (geoip_RU.dat, geosite_RU.dat)"
    ["${green}\\t4.${plain} All"]="${green}\\t4.${plain} 全部"
    ["acme.sh is already installed."]="acme.sh 已安装。"
    ["Installing acme.sh..."]="正在安装 acme.sh..."
    ["Installation of acme.sh failed."]="acme.sh 安装失败。"
    ["Installation of acme.sh succeeded."]="acme.sh 安装成功。"
    ["${green}\\t1.${plain} Get SSL (Domain)"]="${green}\\t1.${plain} 获取 SSL（域名）"
    ["${green}\\t2.${plain} Revoke & Remove"]="${green}\\t2.${plain} 吊销并删除"
    ["${green}\\t3.${plain} Force Renew"]="${green}\\t3.${plain} 强制续期"
    ["${green}\\t4.${plain} Show Existing Domains"]="${green}\\t4.${plain} 显示现有域名"
    ["${green}\\t5.${plain} Set Cert paths for the panel"]="${green}\\t5.${plain} 为面板设置证书路径"
    ["${green}\\t6.${plain} Get SSL for IP Address (6-day cert, auto-renews)"]="${green}\\t6.${plain} 为 IP 地址获取 SSL（6 天证书，自动续期）"
    ["No certificates found to revoke."]="未找到可吊销的证书。"
    ["Existing domains:"]="现有域名："
    ["Could not remove the managed IP certificate."]="无法删除托管的 IP 证书。"
    ["Certificate revoked and removed for domain: %s"]="已吊销并删除域名 %s 的证书"
    ["Cleared panel certificate paths referencing %s; restarting panel."]="已清除引用 %s 的面板证书路径；正在重启面板。"
    ["Invalid domain entered."]="输入的域名无效。"
    ["No certificates found to renew."]="未找到可续期的证书。"
    ["IP certificate renewed."]="IP 证书已续期。"
    ["IP certificate renewal failed."]="IP 证书续期失败。"
    ["Certificate forcefully renewed for domain: %s"]="已强制续期域名 %s 的证书"
    ["No certificates found under /root/cert."]="在 /root/cert 下未找到证书。"
    ["Existing domains and their paths:"]="现有域名及其路径："
    ["Domain: %s"]="域名：%s"
    ["\\tCertificate Path: %s"]="\\t证书路径：%s"
    ["\\tPrivate Key Path: %s"]="\\t私钥路径：%s"
    ["Domain: %s - Certificate or Key missing."]="域名：%s - 证书或私钥缺失。"
    ["Panel certificate (custom path): %s"]="面板证书（自定义路径）：%s"
    ["\\tCovers: %s"]="\\t覆盖范围：%s"
    ["${green}\\t1.${plain} Use a certificate from /root/cert"]="${green}\\t1.${plain} 使用 /root/cert 中的证书"
    ["${green}\\t2.${plain} Enter custom certificate file paths (e.g. certbot, /etc/letsencrypt/...)"]="${green}\\t2.${plain} 输入自定义证书文件路径（例如 certbot、/etc/letsencrypt/...）"
    ["Panel certificate paths set:"]="面板证书路径已设置："
    ["  - Certificate File: %s"]="  - 证书文件：%s"
    ["  - Private Key File: %s"]="  - 私钥文件：%s"
    ["Certificate or private key file not found."]="未找到证书或私钥文件。"
    ["No certificates found."]="未找到证书。"
    ["Available domains:"]="可用域名："
    ["Panel paths set for domain: %s"]="已为域名 %s 设置面板路径"
    ["Registered acme.sh auto-renewal hook for %s."]="已为 %s 注册 acme.sh 自动续期钩子。"
    ["Certificate or private key not found for domain: %s."]="未找到域名 %s 的证书或私钥。"
    ["${yellow}Let's Encrypt SSL Certificate for IP Address${plain}"]="${yellow}Let's Encrypt IP 地址 SSL 证书${plain}"
    ["This will obtain a certificate for your server's IP using the shortlived profile."]="这将使用 shortlived 配置文件为服务器 IP 获取证书。"
    ["${yellow}Certificate valid for ~6 days, auto-renews via acme.sh cron job.${plain}"]="${yellow}证书有效期约 6 天，通过 acme.sh 定时任务自动续期。${plain}"
    ["${yellow}Port 80 must be open and accessible from the internet.${plain}"]="${yellow}80 端口必须开放且可从互联网访问。${plain}"
    ["Starting automatic SSL certificate generation for server IP..."]="正在开始自动为服务器 IP 生成 SSL 证书..."
    ["Using Let's Encrypt shortlived profile (~6 days validity, auto-renews)"]="使用 Let's Encrypt shortlived 配置文件（有效期约 6 天，自动续期）"
    ["Server IP detected: %s"]="检测到服务器 IP：%s"
    ["Could not auto-detect server IP from any provider."]="无法从任何提供商自动检测服务器 IP。"
    ["Issuing certificate for server IP: %s"]="正在为服务器 IP 签发证书：%s"
    ["acme.sh not found, installing..."]="未找到 acme.sh，正在安装..."
    ["Failed to install acme.sh"]="acme.sh 安装失败"
    ["Invalid port provided. Falling back to 80."]="提供的端口无效。回退到 80。"
    ["Port %s is currently in use."]="端口 %s 当前正在使用中。"
    ["Port %s is busy; cannot proceed with issuance."]="端口 %s 被占用；无法继续签发。"
    ["Invalid port provided."]="提供的端口无效。"
    ["Port %s is free and ready for standalone validation."]="端口 %s 空闲，可用于独立验证。"
    ["Using port %s to issue certificate for IP: %s"]="使用端口 %s 为 IP 签发证书：%s"
    ["Reminder: Let's Encrypt still reaches port 80; forward external port 80 to %s for validation."]="提醒：Let's Encrypt 仍会访问 80 端口；请将外部 80 端口转发到 %s 以进行验证。"
    ["Certificate files installed and verified successfully"]="证书文件已成功安装并验证"
    ["Panel paths set for IP: %s"]="已为 IP 设置面板路径：%s"
    ["  - Validity: ~6 days (auto-renews via the x-ui IP certificate job)"]="  - 有效期：约 6 天（通过 x-ui IP 证书任务自动续期）"
    ["${green}IPv6 access URL: https://[%s]:%s%s${plain}"]="${green}IPv6 访问 URL：https://[%s]:%s%s${plain}"
    ["Panel will restart to apply SSL certificate..."]="面板将重启以应用 SSL 证书..."
    ["Error: Certificate or private key file not found for IP: %s."]="错误：未找到 IP %s 的证书或私钥文件。"
    ["Skipping panel path setting."]="跳过面板路径设置。"
    ["acme.sh could not be found. we will install it"]="未找到 acme.sh，将进行安装"
    ["install acme failed, please check logs"]="acme 安装失败，请查看日志"
    ["install socat failed, please check logs"]="socat 安装失败，请查看日志"
    ["install socat succeed..."]="socat 安装成功..."
    ["Domain name cannot be empty. Please try again."]="域名不能为空，请重试。"
    ["Invalid domain format: %s. Please enter a valid domain name."]="域名格式无效：%s。请输入有效的域名。"
    ["Your domain is: %s, checking it..."]="您的域名是：%s，正在检查..."
    ["Existing certificate found for %s, will reuse it."]="已找到 %s 的现有证书，将重复使用。"
    ["Your domain is ready for issuing certificates now..."]="您的域名已可用于签发证书..."
    ["Your input %s is invalid, will use default port 80."]="您输入的 %s 无效，将使用默认端口 80。"
    ["Will use port: %s to issue certificates. Please make sure this port is open."]="将使用端口 %s 签发证书，请确保该端口已开放。"
    ["Issuing certificate failed, please check logs."]="证书签发失败，请检查日志。"
    ["Issuing certificate succeeded, installing certificates..."]="证书签发成功，正在安装证书..."
    ["Using existing certificate, installing certificates..."]="使用已有证书，正在安装证书..."
    ["Default --reloadcmd for ACME is: ${yellow}x-ui restart"]="ACME 默认的 --reloadcmd 为：${yellow}x-ui restart"
    ["This command will run on every certificate issue and renew."]="该命令将在每次签发和续期证书时运行。"
    ["\\n${green}\\t1.${plain} Preset: systemctl reload nginx ; x-ui restart"]="\\n${green}\\t1.${plain} 预设：systemctl reload nginx ; x-ui restart"
    ["${green}\\t2.${plain} Input your own command"]="${green}\\t2.${plain} 输入您自己的命令"
    ["${green}\\t0.${plain} Keep default reloadcmd"]="${green}\\t0.${plain} 保留默认 reloadcmd"
    ["Reloadcmd is: systemctl reload nginx ; x-ui restart"]="reloadcmd 为：systemctl reload nginx ; x-ui restart"
    ["It's recommended to put x-ui restart at the end, so it won't raise an error if other services fails"]="建议将 x-ui restart 放在末尾，这样其他服务失败时不会报错"
    ["Your reloadcmd is: %s"]="您的 reloadcmd 为：%s"
    ["Keep default reloadcmd"]="保留默认 reloadcmd"
    ["Installing certificate succeeded, enabling auto renew..."]="证书安装成功，正在启用自动续期..."
    ["Installing certificate failed, exiting."]="证书安装失败，正在退出。"
    ["Auto renew failed, certificate details:"]="自动续期失败，证书详情："
    ["Auto renew succeeded, certificate details:"]="自动续期成功，证书详情："
    ["Error: Certificate or private key file not found for domain: %s."]="错误：未找到域名 %s 的证书或私钥文件。"
    ["****** Instructions for Use ******"]="****** 使用说明 ******"
    ["Follow the steps below to complete the process:"]="请按以下步骤完成操作："
    ["1. A Cloudflare API Token (recommended, scoped to Zone:DNS:Edit) or the Global API Key + registered email."]="1. Cloudflare API Token（推荐，权限范围为 Zone:DNS:Edit），或 Global API Key + 注册邮箱。"
    ["2. The Domain Name."]="2. 域名。"
    ["3. Once the certificate is issued, you will be prompted to set the certificate for the panel (optional)."]="3. 证书签发后，系统会提示您为面板设置证书（可选）。"
    ["4. The script also supports automatic renewal of the SSL certificate after installation."]="4. 本脚本还支持安装后自动续期 SSL 证书。"
    ["acme.sh could not be found. We will install it."]="未找到 acme.sh，将为您安装。"
    ["Install acme failed, please check logs."]="acme 安装失败，请检查日志。"
    ["Please set a domain name:"]="请设置域名："
    ["Your domain name is set to: %s"]="您的域名已设置为：%s"
    ["Please set the Global API Key:"]="请设置 Global API Key："
    ["Please set up the registered email:"]="请设置注册邮箱："
    ["Please set the API Token:"]="请设置 API Token："
    ["Default CA, Let'sEncrypt fail, script exiting..."]="默认 CA Let'sEncrypt 失败，脚本正在退出..."
    ["Certificate issuance failed, script exiting..."]="证书签发失败，脚本正在退出..."
    ["Certificate issued successfully, Installing..."]="证书签发成功，正在安装..."
    ["Failed to create directory: %s"]="创建目录失败：%s"
    ["Certificate installation failed, script exiting..."]="证书安装失败，脚本正在退出..."
    ["Certificate installed successfully, Turning on automatic updates..."]="证书安装成功，正在开启自动更新..."
    ["Auto update setup failed, script exiting..."]="自动更新设置失败，脚本正在退出..."
    ["The certificate is installed and auto-renewal is turned on. Specific information is as follows:"]="证书已安装且自动续期已开启，具体信息如下："
    ["Installing Speedtest using snap..."]="正在使用 snap 安装 Speedtest..."
    ["Error: Package manager not found. You may need to install Speedtest manually."]="错误：未找到包管理器，您可能需要手动安装 Speedtest。"
    ["Installing Speedtest using %s..."]="正在使用 %s 安装 Speedtest..."
    ["${red}Run as root (needed for install and user management).${nc}"]="${red}请以 root 身份运行（安装和用户管理需要）。${nc}"
    ["${yellow}What do you want to do?\\n1) Use\\n2) Install/Update\\n3) Delete${nc}"]="${yellow}您想做什么？\\n1) 使用\\n2) 安装/更新\\n3) 删除${nc}"
    ["${red}LibreSpeed is not installed!${nc}"]="${red}LibreSpeed 尚未安装！${nc}"
    ["${yellow}Installing/Updating LibreSpeed...${nc}"]="${yellow}正在安装/更新 LibreSpeed...${nc}"
    ["${red}Invalid LibreSpeed release metadata${nc}"]="${red}LibreSpeed 发布元数据无效${nc}"
    ["${yellow}Downloading %s...${nc}"]="${yellow}正在下载 %s...${nc}"
    ["${red}Checksum mismatch!\\n expected: %s\\n actual:   %s${nc}"]="${red}校验和不匹配！\\n 预期：%s\\n 实际：  %s${nc}"
    ["${green}Checksum OK.${nc}"]="${green}校验和正确。${nc}"
    ["${green}LibreSpeed was deleted!${nc}"]="${green}LibreSpeed 已删除！${nc}"
    ["${red}Invalid option.${nc}"]="${red}选项无效。${nc}"
    ["${green}Starting LibreSpeed...${nc}"]="${green}正在启动 LibreSpeed...${nc}"
    ["\\n${green}\\t1.${plain} Install Fail2ban and configure IP Limit"]="\\n${green}\\t1.${plain} 安装 Fail2ban 并配置 IP Limit"
    ["${green}\\t2.${plain} Change Ban Duration"]="${green}\\t2.${plain} 修改封禁时长"
    ["${green}\\t3.${plain} Unban Everyone"]="${green}\\t3.${plain} 解封所有人"
    ["${green}\\t4.${plain} Ban Logs"]="${green}\\t4.${plain} 封禁日志"
    ["${green}\\t5.${plain} Ban an IP Address"]="${green}\\t5.${plain} 封禁一个 IP 地址"
    ["${green}\\t6.${plain} Unban an IP Address"]="${green}\\t6.${plain} 解封一个 IP 地址"
    ["${green}\\t7.${plain} Real-Time Logs"]="${green}\\t7.${plain} 实时日志"
    ["${green}\\t8.${plain} Service Status"]="${green}\\t8.${plain} 服务状态"
    ["${green}\\t9.${plain} Service Restart"]="${green}\\t9.${plain} 重启服务"
    ["${green}\\t10.${plain} Uninstall Fail2ban and IP Limit"]="${green}\\t10.${plain} 卸载 Fail2ban 和 IP Limit"
    ["IP Limit bans apply host-wide and can interrupt other clients behind a shared relay."]="IP Limit 封禁在全主机范围内生效，可能会中断共享中继后的其他客户端。"
    ["Enable IP Limit before changing its ban duration."]="请先启用 IP Limit，再修改其封禁时长。"
    ["${red}%s is not a number! Please, try again.${plain}"]="${red}%s 不是数字！请重试。${plain}"
    ["${green}All users Unbanned successfully.${plain}"]="${green}所有用户已成功解封。${plain}"
    ["${yellow}Cancelled.${plain}"]="${yellow}已取消。${plain}"
    ["${green}IP Address %s has been banned successfully.${plain}"]="${green}IP 地址 %s 已成功封禁。${plain}"
    ["${red}Invalid IP address format! Please try again.${plain}"]="${red}IP 地址格式无效！请重试。${plain}"
    ["${green}IP Address %s has been unbanned successfully.${plain}"]="${green}IP 地址 %s 已成功解封。${plain}"
    ["IP Limit enforcement is opted out."]="已选择不启用 IP Limit 强制执行。"
    ["${green}Fail2ban is not installed. Installing now...!${plain}\\n"]="${green}Fail2ban 尚未安装，正在安装...!${plain}\\n"
    ["${yellow}Could not enable the EPEL repository; fail2ban is only available from EPEL on this distro.${plain}"]="${yellow}无法启用 EPEL 仓库；在此发行版上，fail2ban 仅可从 EPEL 获取。${plain}"
    ["${red}Unsupported operating system. Please check the script and install the necessary packages manually.${plain}\\n"]="${red}不支持的操作系统。请检查脚本并手动安装必要的软件包。${plain}\\n"
    ["${red}Fail2ban installation failed.${plain}\\n"]="${red}Fail2ban 安装失败。${plain}\\n"
    ["${green}Fail2ban installed successfully!${plain}\\n"]="${green}Fail2ban 安装成功！${plain}\\n"
    ["${yellow}Fail2ban is already installed.${plain}\\n"]="${yellow}Fail2ban 已安装。${plain}\\n"
    ["${green}Configuring IP Limit...${plain}\\n"]="${green}正在配置 IP Limit...${plain}\\n"
    ["${green}IP Limit installed and configured successfully!${plain}\\n"]="${green}IP Limit 安装并配置成功！${plain}\\n"
    ["Could not save the IP Limit preference."]="无法保存 IP Limit 偏好设置。"
    ["IP Limit setup did not finish."]="IP Limit 设置未完成。"
    ["${green}\\t1.${plain} Only remove IP Limit configurations"]="${green}\\t1.${plain} 仅移除 IP Limit 配置"
    ["${green}\\t2.${plain} Uninstall Fail2ban and IP Limit"]="${green}\\t2.${plain} 卸载 Fail2ban 和 IP Limit"
    ["IP Limit removal did not finish."]="IP Limit 移除未完成。"
    ["Could not uninstall Fail2ban."]="无法卸载 Fail2ban。"
    ["Keeping Fail2ban because other jails are present or its configuration could not be verified."]="因存在其他 jail 或无法验证其配置，保留 Fail2ban。"
    ["${green}IP Limit removed. Future updates will respect this choice.${plain}\\n"]="${green}IP Limit 已移除，后续更新将遵循此选择。${plain}\\n"
    ["${green}Checking ban logs...${plain}\\n"]="${green}正在检查封禁日志...${plain}\\n"
    ["${red}Fail2ban service is not running!${plain}\\n"]="${red}Fail2ban 服务未运行！${plain}\\n"
    ["${green}Recent system ban activities from fail2ban.log:${plain}"]="${green}fail2ban.log 中最近的系统封禁活动：${plain}"
    ["${yellow}No recent system ban activities found${plain}"]="${yellow}未找到最近的系统封禁活动${plain}"
    ["${green}3X-IPL ban log entries:${plain}"]="${green}3X-IPL 封禁日志条目：${plain}"
    ["${yellow}No ban entries found${plain}"]="${yellow}未找到封禁条目${plain}"
    ["${yellow}Ban log file is empty${plain}"]="${yellow}封禁日志文件为空${plain}"
    ["${red}Ban log file not found at: %s${plain}"]="${red}未找到封禁日志文件：%s${plain}"
    ["\\n${green}Current jail status:${plain}"]="\\n${green}当前 jail 状态：${plain}"
    ["${yellow}Unable to get jail status${plain}"]="${yellow}无法获取 jail 状态${plain}"
    ["IP Limit bans need iptables and ip6tables, which could not be installed."]="IP Limit 封禁需要 iptables 和 ip6tables，但无法安装它们。"
    ["${green}Ip Limit jail files created with a bantime of %s minutes.${plain}"]="${green}已创建 IP Limit jail 文件，封禁时长为 %s 分钟。${plain}"
    ["${green}Panel is secure with SSL.${plain}"]="${green}面板已通过 SSL 保护。${plain}"
    ["\\n${red}Warning: No Cert and Key found! The panel is not secure.${plain}"]="\\n${red}警告：未找到证书和私钥！面板不安全。${plain}"
    ["Please obtain a certificate or set up SSH port forwarding."]="请获取证书或设置 SSH 端口转发。"
    ["\\n${green}Current SSH Port Forwarding Configuration:${plain}"]="\\n${green}当前 SSH 端口转发配置：${plain}"
    ["Standard SSH command:"]="标准 SSH 命令："
    ["\\nIf using SSH key:"]="\\n如果使用 SSH 密钥："
    ["\\nAfter connecting, access the panel at:"]="\\n连接后，通过以下地址访问面板："
    ["\\nChoose an option:"]="\\n请选择一个选项："
    ["${green}1.${plain} Set listen IP"]="${green}1.${plain} 设置监听 IP"
    ["${green}2.${plain} Clear listen IP"]="${green}2.${plain} 清除监听 IP"
    ["${green}0.${plain} Back to Main Menu"]="${green}0.${plain} 返回主菜单"
    ["\\nNo listenIP configured. Choose an option:"]="\\n尚未配置监听 IP。请选择一个选项："
    ["1. Use default IP (127.0.0.1)"]="1. 使用默认 IP (127.0.0.1)"
    ["2. Set a custom IP"]="2. 设置自定义 IP"
    ["The listen IP was not set."]="未设置监听 IP。"
    ["${green}listen IP has been set to %s.${plain}"]="${green}监听 IP 已设置为 %s。${plain}"
    ["\\n${green}SSH Port Forwarding Configuration:${plain}"]="\\n${green}SSH 端口转发配置：${plain}"
    ["${green}Current listen IP is already set to %s.${plain}"]="${green}当前监听 IP 已设置为 %s。${plain}"
    ["${green}Listen IP has been cleared.${plain}"]="${green}监听 IP 已清除。${plain}"
    ["The listen IP was not cleared."]="未清除监听 IP。"
    ["PostgreSQL does not appear to be installed on this system."]="本系统似乎未安装 PostgreSQL。"
    ["${green}PostgreSQL is listening on port 5432:${plain}"]="${green}PostgreSQL 正在监听 5432 端口：${plain}"
    ["${red}Nothing is listening on port 5432 - the database is not running.${plain}"]="${red}5432 端口无监听进程 - 数据库未运行。${plain}"
    ["PostgreSQL stop signal sent."]="已发送 PostgreSQL 停止信号。"
    ["PostgreSQL set to start automatically on boot."]="PostgreSQL 已设置为开机自启。"
    ["Failed to enable PostgreSQL autostart."]="启用 PostgreSQL 开机自启失败。"
    ["No PostgreSQL log found."]="未找到 PostgreSQL 日志。"
    ["PostgreSQL is not installed. Use option 1 (Install PostgreSQL) in this menu first."]="尚未安装 PostgreSQL。请先使用本菜单的选项 1（安装 PostgreSQL）。"
    ["${yellow}This panel was using PostgreSQL.${plain}"]="${yellow}此面板此前使用的是 PostgreSQL。${plain}"
    ["${red}WARNING:${plain} purging removes the PostgreSQL server and ${red}ALL${plain} of its databases on"]="${red}警告：${plain}清除将删除 PostgreSQL 服务器及其在本机上的${red}全部${plain}数据库，"
    ["this machine, including any used by other applications. This cannot be undone."]="包括其他应用程序使用的数据库。此操作无法撤销。"
    ["Left PostgreSQL installed; its data was not removed."]="已保留 PostgreSQL 安装；其数据未被删除。"
    ["Unsupported distro for automatic PostgreSQL purge: %s. Remove it manually."]="不支持自动清除 PostgreSQL 的发行版：%s。请手动删除。"
    ["PostgreSQL has been purged."]="PostgreSQL 已清除。"
    ["${yellow}PostgreSQL %s is not available for this system; installing the distribution's PostgreSQL instead.${plain}"]="${yellow}本系统不支持 PostgreSQL %s；改为安装发行版自带的 PostgreSQL。${plain}"
    ["${red}Unsupported distro for automatic PostgreSQL install: %s${plain}"]="${red}不支持自动安装 PostgreSQL 的发行版：%s${plain}"
    ["${yellow}Warning: could not update pg_hba.conf; PostgreSQL may reject the panel's TCP login (ident auth).${plain}"]="${yellow}警告：无法更新 pg_hba.conf；PostgreSQL 可能会拒绝面板的 TCP 登录（ident 认证）。${plain}"
    ["${yellow}Installing PostgreSQL client tools (pg_dump/pg_restore)...${plain}"]="${yellow}正在安装 PostgreSQL 客户端工具 (pg_dump/pg_restore)...${plain}"
    ["Invalid PostgreSQL major version '%s' (expected a number like 17)."]="PostgreSQL 主版本号 '%s' 无效（应为 17 之类的数字）。"
    ["PostgreSQL client tools are already installed (version %s)."]="PostgreSQL 客户端工具已安装（版本 %s）。"
    ["Installed PostgreSQL client tools are version %s; version %s or newer is required."]="已安装的 PostgreSQL 客户端工具版本为 %s；需要 %s 或更高版本。"
    ["Note: packages installed inside the container are lost when the container is recreated."]="注意：容器内安装的软件包会在容器重建时丢失。"
    ["postgresql-client-%s is not in the distribution repositories; adding the official PostgreSQL apt repository..."]="发行版仓库中没有 postgresql-client-%s；正在添加 PostgreSQL 官方 apt 仓库..."
    ["Could not determine the Enterprise Linux release; install the PostgreSQL %s client tools manually."]="无法确定 Enterprise Linux 版本；请手动安装 PostgreSQL %s 客户端工具。"
    ["postgresql%s is not in the enabled repositories; adding the official PostgreSQL yum repository..."]="已启用的仓库中没有 postgresql%s；正在添加 PostgreSQL 官方 yum 仓库..."
    ["Unsupported OS '%s'; install the PostgreSQL client tools manually."]="不支持的操作系统 '%s'；请手动安装 PostgreSQL 客户端工具。"
    ["pg_dump/pg_restore are still unavailable after installation."]="安装后 pg_dump/pg_restore 仍不可用。"
    ["PostgreSQL client tools are version %s after installation but %s or newer is required; install them manually."]="安装后 PostgreSQL 客户端工具版本为 %s，但需要 %s 或更高版本；请手动安装。"
    ["PostgreSQL client tools are ready (version %s)."]="PostgreSQL 客户端工具已就绪（版本 %s）。"
    ["PostgreSQL already appears to be installed on this system."]="本系统似乎已安装 PostgreSQL。"
    ["Installing PostgreSQL server and creating a dedicated user/database..."]="正在安装 PostgreSQL 服务器并创建专用用户/数据库..."
    ["PostgreSQL installation failed."]="PostgreSQL 安装失败。"
    ["Could not install pg_dump/pg_restore (panel DB backup may be unavailable)."]="无法安装 pg_dump/pg_restore（面板数据库备份可能不可用）。"
    ["PostgreSQL is installed and ready."]="PostgreSQL 已安装并就绪。"
    ["${green}Connection DSN:${plain} %s"]="${green}连接 DSN：${plain} %s"
    ["${yellow}Use option 2 to migrate your SQLite data and switch the panel to PostgreSQL.${plain}"]="${yellow}使用选项 2 迁移 SQLite 数据，并将面板切换到 PostgreSQL。${plain}"
    ["x-ui is not installed."]="x-ui 尚未安装。"
    ["${yellow}This copies your current SQLite data into a PostgreSQL database,${plain}"]="${yellow}这会将当前的 SQLite 数据复制到 PostgreSQL 数据库，${plain}"
    ["${yellow}then switches the panel to PostgreSQL and restarts it.${plain}"]="${yellow}然后将面板切换到 PostgreSQL 并重启面板。${plain}"
    ["${red}Any existing panel tables in the destination will be cleared and overwritten.${plain}"]="${red}目标数据库中现有的面板数据表将被清空并覆盖。${plain}"
    ["A PostgreSQL database was created in this session:"]="本次会话中已创建 PostgreSQL 数据库："
    ["${green}\\t1.${plain} Install PostgreSQL locally and create a dedicated user/db (recommended)"]="${green}\\t1.${plain} 在本地安装 PostgreSQL 并创建专用用户/数据库（推荐）"
    ["${green}\\t2.${plain} Use an existing PostgreSQL server (enter DSN)"]="${green}\\t2.${plain} 使用现有的 PostgreSQL 服务器（输入 DSN）"
    ["Installing PostgreSQL locally (this may take a moment)..."]="正在本地安装 PostgreSQL（可能需要一些时间）..."
    ["PostgreSQL installation failed. Aborting migration."]="PostgreSQL 安装失败。正在中止迁移。"
    ["Could not install pg_dump/pg_restore (in-panel DB backup/restore may be unavailable)."]="无法安装 pg_dump/pg_restore（面板内数据库备份/恢复可能不可用）。"
    ["Stopping panel to take a consistent snapshot..."]="正在停止面板以获取一致性快照..."
    ["Migrating data into PostgreSQL..."]="正在将数据迁移到 PostgreSQL..."
    ["Migration failed. The panel was NOT switched to PostgreSQL."]="迁移失败。面板未切换到 PostgreSQL。"
    ["Wrote database settings to %s (XUI_DB_TYPE=postgres)."]="已将数据库设置写入 %s (XUI_DB_TYPE=postgres)。"
    ["Restarting panel on PostgreSQL..."]="正在以 PostgreSQL 重启面板..."
    ["Migration complete. The panel is now running on PostgreSQL."]="迁移完成。面板现已运行在 PostgreSQL 上。"
    ["Panel did not come up. Check logs (main menu option 17). Your SQLite data is left intact."]="面板未能启动。请查看日志（主菜单选项 17）。SQLite 数据保持完好。"
    ["Run this option as root (sudo x-ui)."]="请以 root 身份运行此选项 (sudo x-ui)。"
    ["x-ui is not installed at %s/x-ui."]="x-ui 未安装在 %s/x-ui。"
    ["Maintenance setup script not found at %s. Update x-ui first."]="未在 %s 找到维护设置脚本。请先更新 x-ui。"
    ["${green}=== PostgreSQL Automatic Maintenance Setup ===${plain}"]="${green}=== PostgreSQL 自动维护设置 ===${plain}"
    ["${yellow}This prepares local PostgreSQL 16-18 (Debian/Ubuntu with systemd) for optional${plain}"]="${yellow}这将为本地 PostgreSQL 16-18（使用 systemd 的 Debian/Ubuntu）准备可选的${plain}"
    ["${yellow}automatic public.clients compaction:${plain}"]="${yellow}public.clients 自动压缩：${plain}"
    ["  - Verifies the active local PostgreSQL target and restricted owner role"]="  - 验证当前本地 PostgreSQL 目标和受限所有者角色"
    ["  - Installs matching pg_repack (>=1.5.3) and pgstattuple from configured apt sources if missing"]="  - 如缺失，从已配置的 apt 源安装匹配的 pg_repack (>=1.5.3) 和 pgstattuple"
    ["  - Applies restricted owner-mode grants, data-directory helper, and minimal --x traversal ACLs"]="  - 应用受限所有者模式授权、数据目录辅助工具和最小化的 --x 遍历 ACL"
    ["  - Enrolls the unprivileged xui-pg-maintenance runner, enables the 1-minute systemd timer,"]="  - 注册无特权的 xui-pg-maintenance 运行器，启用 1 分钟 systemd 定时器，"
    ["    verifies runner readiness, and enables automatic maintenance (preserving schedule, default 03:00)"]="    验证运行器就绪状态，并启用自动维护（保留计划，默认 03:00）"
    ["${yellow}No compaction is forced during setup; scheduled compaction runs only when thresholds are met.${plain}"]="${yellow}设置期间不会强制压缩；计划压缩仅在达到阈值时运行。${plain}"
    ["PostgreSQL automatic maintenance is configured and enabled."]="PostgreSQL 自动维护已配置并启用。"
    ["PostgreSQL automatic maintenance setup did not complete. Review the error above; no unsafe changes were forced."]="PostgreSQL 自动维护设置未完成。请查看上方错误；未强制执行任何不安全的更改。"
    ["${green}\\t1.${plain} ${green}Install${plain} PostgreSQL (server + client + xui db)"]="${green}\\t1.${plain} ${green}安装${plain} PostgreSQL（服务器 + 客户端 + xui 数据库）"
    ["${green}\\t3.${plain} Status (clusters & port 5432)"]="${green}\\t3.${plain} 状态（集群与 5432 端口）"
    ["${green}\\t4.${plain} ${green}Start${plain} PostgreSQL"]="${green}\\t4.${plain} ${green}启动${plain} PostgreSQL"
    ["${green}\\t5.${plain} ${red}Stop${plain} PostgreSQL"]="${green}\\t5.${plain} ${red}停止${plain} PostgreSQL"
    ["${green}\\t6.${plain} Restart PostgreSQL"]="${green}\\t6.${plain} 重启 PostgreSQL"
    ["${green}\\t7.${plain} ${green}Enable${plain} Autostart on boot"]="${green}\\t7.${plain} ${green}启用${plain}开机自启"
    ["${green}\\t8.${plain} View PostgreSQL Log"]="${green}\\t8.${plain} 查看 PostgreSQL 日志"
    ["${green}\\t9.${plain} Convert SQLite ${green}.db <-> .dump${plain}"]="${green}\\t9.${plain} 转换 SQLite ${green}.db <-> .dump${plain}"
    ["${green}\\t10.${plain} Install/Upgrade client tools (pg_dump/pg_restore)"]="${green}\\t10.${plain} 安装/升级客户端工具 (pg_dump/pg_restore)"
    ["${green}\\t11.${plain} ${green}Setup & Enable${plain} Automatic Maintenance"]="${green}\\t11.${plain} ${green}设置并启用${plain}自动维护"
    ["x-ui binary not found at %s. Is the panel installed?"]="未在 %s 找到 x-ui 二进制文件。面板是否已安装？"
    ["This x-ui build does not support .db <-> .dump conversion yet."]="此 x-ui 构建尚不支持 .db <-> .dump 转换。"
    ["Update the panel first (x-ui update) to a version with 'migrate-db --dump/--restore'."]="请先将面板更新 (x-ui update) 到支持 'migrate-db --dump/--restore' 的版本。"
    ["Input file not found: %s"]="输入文件不存在：%s"
    ["Usage: ${green}x-ui migrateDB [file.db|file.dump] [output]${plain}"]="用法：${green}x-ui migrateDB [file.db|file.dump] [output]${plain}"
    ["Dumping SQLite database to SQL text:"]="正在将 SQLite 数据库转储为 SQL 文本："
    ["Done. Wrote %s."]="完成。已写入 %s。"
    ["Dump failed."]="转储失败。"
    ["Refusing to restore into the live database (%s) while x-ui is running."]="拒绝在 x-ui 运行期间恢复到正在使用的数据库 (%s)。"
    ["Stop the panel first (x-ui stop) or choose a different output path."]="请先停止面板 (x-ui stop)，或选择其他输出路径。"
    ["Rebuilding SQLite database from SQL text:"]="正在根据 SQL 文本重建 SQLite 数据库："
    ["Done. Created %s."]="完成。已创建 %s。"
    ["Restore failed."]="恢复失败。"
    ["Convert between a SQLite ${green}.db${plain} and a portable ${green}.dump${plain} (direction auto-detected)."]="在 SQLite ${green}.db${plain} 与可移植的 ${green}.dump${plain} 之间转换（自动检测方向）。"
    ["Choose an option: "]="请选择: "
    ["Choose an option (a running panel will restart to apply the change): "]="请选择（运行中的面板将重启以应用更改）: "
    ["Would you like to modify --reloadcmd for ACME? (y/n): "]="是否修改 ACME 的 --reloadcmd？(y/n): "
    ["Please enter your reloadcmd (example: systemctl reload nginx ; x-ui restart): "]="请输入 reloadcmd（例如: systemctl reload nginx ; x-ui restart）: "
    ["Please set the login username [default is a random username]: "]="请设置登录用户名 [默认随机生成]: "
    ["Please set the login password [default is a random password]: "]="请设置登录密码 [默认随机生成]: "
    ["Do you want to disable currently configured two-factor authentication? (y/n): "]="是否禁用当前配置的双因素认证？(y/n): "
    ["Please enter your server's public IPv4 address: "]="请输入服务器的公网 IPv4 地址: "
    ["Generate SSL certificate for IP now? [y/N]: "]="现在为 IP 生成 SSL 证书？[y/N]: "
    ["Enter the ports you want to open (e.g. 80,443,2053 or range 400-500): "]="输入要开放的端口（如 80,443,2053 或范围 400-500）: "
    ["Enter your choice (1 or 2): "]="请输入选择（1 或 2）: "
    ["Enter the rule numbers you want to delete (1, 2, etc.): "]="输入要删除的规则编号（1, 2 等）: "
    ["Enter the ports you want to delete (e.g. 80,443,2053 or range 400-500): "]="输入要删除的端口（如 80,443,2053 或范围 400-500）: "
    ["Please enter a domain from the list to revoke and remove the certificate: "]="从列表中输入要吊销并删除证书的域名: "
    ["Please enter a domain from the list to renew the SSL certificate: "]="从列表中输入要续期 SSL 证书的域名: "
    ["Certificate file path (fullchain): "]="证书文件路径（fullchain）: "
    ["Private key file path: "]="私钥文件路径: "
    ["Please choose a domain to set the panel paths: "]="请选择要设置面板路径的域名: "
    ["Port to use for ACME HTTP-01 listener (default 80): "]="ACME HTTP-01 监听端口（默认 80）: "
    ["Enter another port for acme.sh standalone listener (leave empty to abort): "]="输入 acme.sh 独立监听的其他端口（留空取消）: "
    ["Please enter your domain name: "]="请输入域名: "
    ["Please choose which port to use (default is 80): "]="请选择使用的端口（默认 80）: "
    ["Input your domain here: "]="在此输入域名: "
    ["Are you using a Cloudflare API Token or Global API Key? (t/g) [Default t]: "]="使用 Cloudflare API Token 还是 Global API Key？(t/g) [默认 t]: "
    ["Input your key here: "]="在此输入 Key: "
    ["Input your email here: "]="在此输入邮箱: "
    ["Input your token here: "]="在此输入 Token: "
    ["Please enter new Ban Duration in Minutes [default 30]: "]="请输入新的封禁时长（分钟）[默认 30]: "
    ["Enter the IP address you want to ban: "]="输入要封禁的 IP 地址: "
    ["Enter the IP address you want to unban: "]="输入要解封的 IP 地址: "
    ["Select an option (1 or 2): "]="请选择（1 或 2）: "
    ["Enter custom IP to listen on: "]="输入要监听的自定义 IP: "
    ["Enter PostgreSQL DSN (postgres://user:pass@host:port/dbname?sslmode=disable): "]="输入 PostgreSQL DSN（postgres://user:pass@host:port/dbname?sslmode=disable）: "
    ["Required PostgreSQL major version (empty = any): "]="需要的 PostgreSQL 主版本（留空 = 任意）: "
    ["Input file [%s]: "]="输入文件 [%s]: "
    ["Output file (leave empty to auto-name next to input): "]="输出文件（留空则在输入文件旁自动命名）: "
    ["Please enter your selection [0-2]: "]="请输入选项 [0-2]: "
    ["Enter your custom Web Base Path: "]="输入自定义面板访问路径: "
    ["Restart the panel, Attention: Restarting the panel will also restart xray"]="重启面板，注意：重启面板也会重启 xray"
    ["This function will update all x-ui components to the latest version, and the data will not be lost. Do you want to continue?"]="此功能会将所有 x-ui 组件更新到最新版本，数据不会丢失。是否继续？"
    ["This will update x-ui to the latest DEV commit (the rolling 'dev-latest' build, not a stable release). Your data is preserved. Continue?"]="这会将 x-ui 更新到最新 DEV 提交（滚动的 'dev-latest' 构建，非稳定版）。数据会保留。是否继续？"
    ["This function will update the menu to the latest changes."]="此功能会将菜单更新到最新版本。"
    ["Are you sure you want to uninstall the panel? xray will also uninstalled!"]="确定要卸载面板吗？xray 也会被卸载！"
    ["Are you sure to reset the username and password of the panel?"]="确定要重置面板的用户名和密码吗？"
    ["Are you sure to reset all panel settings, Account data will not be lost, Username and password will not change"]="确定要重置所有面板设置吗？账户数据不会丢失，用户名和密码不变"
    ["Block ping (ICMP echo requests) on IPv4 and IPv6?"]="在 IPv4 和 IPv6 上屏蔽 ping（ICMP echo 请求）？"
    ["Allow ping (ICMP echo requests) on IPv4 and IPv6?"]="在 IPv4 和 IPv6 上允许 ping（ICMP echo 请求）？"
    ["Do you want to proceed?"]="是否继续？"
    ["Is %s the correct incoming public IPv4 address for this server?"]="%s 是这台服务器正确的公网 IPv4 地址吗？"
    ["Do you confirm the information and wish to proceed? [y/n]"]="确认信息无误并继续？[y/n]"
    ["Enable IP Limit and restart the running panel to apply the choice?"]="启用 IP Limit 并重启运行中的面板以应用？"
    ["Proceed with Unbanning everyone from IP Limit jail?"]="确定解封 IP Limit 中的所有人？"
    ["Install Fail2ban and enable IP Limit?"]="安装 Fail2ban 并启用 IP Limit？"
    ["Also purge PostgreSQL and delete all of its data?"]="同时清除 PostgreSQL 并删除其全部数据？"
    ["Run setup anyway (ensures the xui database/user exist)?"]="仍要运行设置（确保 xui 数据库/用户存在）？"
    ["Continue?"]="是否继续？"
    ["Migrate into this database?"]="迁移到这个数据库？"
    ["Continue with PostgreSQL automatic maintenance setup?"]="继续 PostgreSQL 自动维护设置？"
    ["Output %s already exists and will be overwritten. Continue?"]="输出 %s 已存在，将被覆盖。是否继续？"
    ["[Default %s]"]="[默认 %s]"
    ["Would you like to set this certificate for the panel? (y/n): "]="是否将此证书设置为面板证书？(y/n): "
    ["Choose [1]: "]="请选择 [1]: "
    ["x-ui control menu usages (subcommands):"]="x-ui 控制菜单用法（子命令）:"
    ["Admin Management Script"]="管理脚本"
    ["Current Status"]="当前状态"
    ["Current Settings"]="当前设置"
    ["Enable Autostart on OS Startup"]="启用开机自启"
    ["Disable Autostart on OS Startup"]="禁用开机自启"
    ["Check logs"]="查看日志"
    ["Check Fail2ban ban logs"]="查看 Fail2ban 封禁日志"
    ["Update to Dev channel (latest)"]="更新到开发版（最新）"
    ["Update all geo files"]="更新全部 Geo 文件"
    ["Convert .db <-> .dump (SQLite)"]="转换 .db <-> .dump（SQLite）"
    ["Upgrade pg_dump/pg_restore tools"]="升级 pg_dump/pg_restore 工具"
    ["Legacy version"]="旧版本"
    ["Default"]="默认"
    ["${yellow}firewalld was pulled in by fail2ban and has been disabled so it does not block your ports after a reboot.${plain}"]="${yellow}firewalld 是被 fail2ban 拉入的，已禁用，以免重启后封堵您的端口。${plain}"
    ["${green}\\t2.${plain} Migrate SQLite ${green}->${plain} PostgreSQL"]="${green}\\t2.${plain} 迁移 SQLite ${green}->${plain} PostgreSQL"
    ["Are you sure you want to reset all panel settings, Account data will not be lost, Username and password will not change"]="确定要重置全部面板设置吗？账号数据不会丢失，用户名和密码不会改变"
    ["Apply this Web Base Path?"]="应用这个 Web 访问路径吗？"
    ["Unsupported OS for automatic socat installation"]="当前操作系统不支持自动安装 socat"
    ["Found incomplete acme.sh state for %s (no valid certificate files); cleaning it up and re-issuing."]="发现 %s 的 acme.sh 状态不完整（无有效证书文件），正在清理并重新签发。"
    ["${yellow}The certificate also covers:${plain} %s"]="${yellow}该证书还覆盖：${plain} %s"
    ["Loyalsoldier datasets"]="Loyalsoldier 数据集"
    ["FDeghy datasets"]="FDeghy 数据集"
    ["runetfreedom datasets"]="runetfreedom 数据集"
    ["geo files"]="Geo 文件"
    ["${red}Missing dependency: %s${nc}"]="${red}缺少依赖：%s${nc}"
    ["${red}Unsupported architecture: %s${nc}"]="${red}不支持的架构：%s${nc}"
    ["${red}No release asset named %s${nc}"]="${red}没有名为 %s 的发布文件${nc}"
    ["${red}No checksum available, aborting.${nc}"]="${red}无可用校验和，正在中止。${nc}"
    ["${red}Install failed.${nc}"]="${red}安装失败。${nc}"
    ["${red}Could not create user %s${nc}"]="${red}无法创建用户 %s${nc}"
    ["Invalid public IPv6 in XUI_SSL_IPV6: %s\\n"]="XUI_SSL_IPV6 中的公网 IPv6 无效：%s\\n"
    ["Detecting public IPv6 addresses...\\n"]="正在检测公网 IPv6 地址...\\n"
    ["\\nDetected IPv6 (%s):\\n%s\\n"]="\\n检测到 IPv6（%s）：\\n%s\\n"
    ["\\nDetected IPv6 candidates:\\n"]="\\n检测到的 IPv6 候选地址：\\n"
    ["Choose a number, m for manual entry, or Enter to skip: "]="输入编号选择，输入 m 手动填写，或直接回车跳过："
    ["Invalid selection.\\n"]="选择无效。\\n"
    ["No suitable public IPv6 address was detected.\\n"]="未检测到合适的公网 IPv6 地址。\\n"
    ["Temporary IPv6 addresses can change; renewal requires this address to remain reachable.\\n"]="临时 IPv6 地址可能会变化；续期要求该地址保持可达。\\n"
    ["Include %s in the SSL certificate? [y/N]: "]="将 %s 加入 SSL 证书吗？[y/N]："
    ["Please answer y or n.\\n"]="请回答 y 或 n。\\n"
    ["Enter a public IPv6 address manually or press Enter to skip: "]="手动输入公网 IPv6 地址，或直接回车跳过："
    ["Invalid public IPv6 address. Enter one address, without a subnet or zone ID.\\n"]="公网 IPv6 地址无效。请输入单个地址，不要带子网或区域 ID。\\n"
    ["Dual-stack IP certificates require acme.sh 3.1.5 or newer. Upgrade acme.sh and retry; the confirmed IPv6 was not omitted.\\n"]="双栈 IP 证书需要 acme.sh 3.1.5 或更新版本。请升级 acme.sh 后重试；已确认的 IPv6 未被省略。\\n"
    ["Cannot serve HTTP-01 over both IPv4 and IPv6 on port %s. Check socat, IPv6 support and port conflicts. No certificate request was sent.\\n"]="无法在端口 %s 上同时通过 IPv4 和 IPv6 提供 HTTP-01 验证。请检查 socat、IPv6 支持和端口冲突。未发送证书申请。\\n"
    ["Could not enable the OpenRC cron service for IP certificate renewal.\\n"]="无法为 IP 证书续期启用 OpenRC cron 服务。\\n"
    ["IP certificates require flock. Install it and retry.\\n"]="IP 证书需要 flock。请安装后重试。\\n"
    ["Wait for the existing acme.sh command to finish, then retry IP certificate setup.\\n"]="请等待现有的 acme.sh 命令完成，然后重试 IP 证书设置。\\n"
    ["An existing acme.sh command started during migration. Retry IP certificate setup after it exits.\\n"]="迁移期间启动了另一个 acme.sh 命令。请等它退出后重试 IP 证书设置。\\n"
    ["Could not remove disposable IP certificate files at %s.\\n"]="无法删除 %s 处的一次性 IP 证书文件。\\n"
    ["Invalid IP certificate generation journal. Keep recovery files at %s.\\n"]="IP 证书生成日志无效。请保留 %s 处的恢复文件。\\n"
    ["Invalid ACME home in the IP certificate journal. Keep recovery files at %s.\\n"]="IP 证书日志中的 ACME 主目录无效。请保留 %s 处的恢复文件。\\n"
    ["ACME recovery copy remains at %s\\n"]="ACME 恢复副本保留在 %s\\n"
    ["IP certificate recovery could not complete. Keep recovery files at %s and retry after resolving the error.\\n"]="IP 证书恢复未能完成。请保留 %s 处的恢复文件，解决问题后重试。\\n"
    ["Could not detach the IP certificate journal at %s\\n"]="无法分离 %s 处的 IP 证书日志\\n"
    ["Could not remove the disposable IP certificate journal at %s\\n"]="无法删除 %s 处的一次性 IP 证书日志\\n"
    ["Could not clear the IP certificate reload marker.\\n"]="无法清除 IP 证书重载标记。\\n"
    ["A valid certificate is installed. Panel reload failed and will be retried by the IP certificate job.\\n"]="已安装有效证书。面板重载失败，将由 IP 证书任务重试。\\n"
    ["Could not read crontab: %s\\n"]="无法读取 crontab：%s\\n"
    ["IP certificate issuance failed. Check external port 80 on each selected address.\\n"]="IP 证书签发失败。请检查每个所选地址的外部 80 端口。\\n"
    ["Could not stage the IP certificate and key.\\n"]="无法暂存 IP 证书和私钥。\\n"
    ["Staged IP certificate failed SAN, validity or private-key checks.\\n"]="暂存的 IP 证书未通过 SAN、有效期或私钥检查。\\n"
    ["CA revocation failed. Removing local renewal state and files.\\n"]="CA 吊销失败。正在删除本地续期状态和文件。\\n"
    ["Could not remove incomplete renewal helper %s\\n"]="无法删除不完整的续期辅助脚本 %s\\n"
    ["Invalid IP certificate identifier; no ACME request was sent.\\n"]="IP 证书标识无效；未发送 ACME 请求。\\n"
    ["IP certificate renewal requires crontab.\\n"]="IP 证书续期需要 crontab。\\n"
    ["unknown"]="未知"
    ["stable"]="稳定地址"
    ["temporary"]="临时地址"
    ["default route"]="默认路由"
)
t() {
    if [[ "${xui_lang}" == "zh" && -n "${_xui_i18n_zh[$1]:-}" ]]; then
        printf '%s' "${_xui_i18n_zh[$1]}"
    else
        printf '%s' "$1"
    fi
}
tf() {
    # printf-style variant of t(): tf "Port %s is in use" "$port"
    local _fmt
    _fmt="$(t "$1")"
    shift
    # shellcheck disable=SC2059
    printf "${_fmt}" "$@"
}
select_language() {
    echo -e "\n${green}$(t "Select language / 选择语言")${plain}"
    echo -e "  ${green}1.${plain} English"
    echo -e "  ${green}2.${plain} 简体中文"
    read -rp "[1-2]: " _lang_choice
    case "${_lang_choice}" in
        1) xui_lang="en" ;;
        2) xui_lang="zh" ;;
        *) before_show_menu; return ;;
    esac
    mkdir -p "$(dirname "${XUI_LANG_FILE}")" 2>/dev/null
    echo "${xui_lang}" > "${XUI_LANG_FILE}" 2>/dev/null || echo "${xui_lang}" > "${HOME}/.x-ui-menu-lang" 2>/dev/null
    if [[ "${xui_lang}" == "zh" ]]; then
        LOGI "$(t "Language set to Simplified Chinese")"
    else
        LOGI "Language set to English"
    fi
    before_show_menu
}
# --- end i18n -----------------------------------------------------------------

#Add some basic function here
function LOGD() {
    echo -e "${yellow}[DEG] $* ${plain}"
}

function LOGW() {
    echo -e "${yellow}[WRN] $* ${plain}"
}

function LOGE() {
    echo -e "${red}[ERR] $* ${plain}"
}

function LOGI() {
    echo -e "${green}[INF] $* ${plain}"
}

# Port helpers: detect listener and owning process (best effort)
is_port_in_use() {
    local port="$1"
    if command -v ss > /dev/null 2>&1; then
        ss -ltn 2> /dev/null | awk -v p=":${port}$" '$4 ~ p {found = 1} END {exit !found}'
        return
    fi
    if command -v netstat > /dev/null 2>&1; then
        netstat -lnt 2> /dev/null | awk -v p=":${port}$" '$4 ~ p {found = 1} END {exit !found}'
        return
    fi
    if command -v lsof > /dev/null 2>&1; then
        lsof -nP -iTCP:${port} -sTCP:LISTEN > /dev/null 2>&1 && return 0
    fi
    return 1
}

# Simple helpers for domain/IP validation
is_ipv4() {
    [[ "$1" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] && return 0 || return 1
}
# BEGIN GENERATED IP SSL HELPERS
# shellcheck shell=bash
# Shared IP-certificate helpers, embedded into both standalone entry points.
# Keep this file free of top-level work and optional runtime dependencies.
# i18n: use the menu translator when present, otherwise identity.
if ! declare -F t > /dev/null; then
    t() { printf '%s' "$1"; }
fi

ip_ssl_ipv4() {
    local value="$1" octet
    local -a octets
    [[ "$value" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
    IFS=. read -r -a octets <<< "$value"
    for octet in "${octets[@]}"; do
        [[ "$octet" =~ ^(0|[1-9][0-9]{0,2})$ ]] && ((10#$octet <= 255)) || return 1
    done
}

ip_ssl_expand_ipv6() {
    local value="$1" prefix tail group count missing i
    local -a octets left=() right=() groups=()
    if [[ "$value" == *.* ]]; then
        tail="${value##*:}"
        ip_ssl_ipv4 "$tail" || return 1
        [[ "$value" == *:* ]] || return 1
        IFS=. read -r -a octets <<< "$tail"
        printf -v tail '%x:%x' "$((10#${octets[0]} * 256 + 10#${octets[1]}))" "$((10#${octets[2]} * 256 + 10#${octets[3]}))"
        value="${value%:*}:$tail"
    fi
    [[ "$value" =~ ^[[:xdigit:]:]+$ && "$value" != *:::* ]] || return 1
    [[ "$value" != :* || "$value" == ::* ]] || return 1
    [[ "$value" != *: || "$value" == *:: ]] || return 1
    if [[ "$value" == *::* ]]; then
        prefix="${value%%::*}"
        tail="${value#*::}"
        [[ "$tail" != *::* ]] || return 1
        [[ -z "$prefix" ]] || IFS=: read -r -a left <<< "$prefix"
        [[ -z "$tail" ]] || IFS=: read -r -a right <<< "$tail"
        count=$((${#left[@]} + ${#right[@]}))
        ((count < 8)) || return 1
        missing=$((8 - count))
        groups=("${left[@]}")
        for ((i = 0; i < missing; i++)); do groups+=(0); done
        groups+=("${right[@]}")
    else
        [[ "$value" != :* && "$value" != *: ]] || return 1
        IFS=: read -r -a groups <<< "$value"
        ((${#groups[@]} == 8)) || return 1
    fi
    for group in "${groups[@]}"; do
        [[ "$group" =~ ^[[:xdigit:]]{1,4}$ ]] || return 1
    done
    for ((i = 0; i < 8; i++)); do
        ((i == 0)) || printf ':'
        printf '%04x' "$((16#${groups[i]}))"
    done
    printf '\n'
}

is_ipv6() { ip_ssl_expand_ipv6 "$1" > /dev/null; }

ip_ssl_public_ipv6() {
    local expanded first second
    expanded=$(ip_ssl_expand_ipv6 "$1") || return 1
    first="${expanded%%:*}"
    second="${expanded#*:}"; second="${second%%:*}"
    ((16#$first >= 0x2000 && 16#$first <= 0x3fff)) || return 1
    # Exclude protocol assignments, documentation and deprecated 6to4 space.
    [[ "$first" != 2002 ]] || return 1
    [[ "$first:$second" != 2001:0db8 ]] || return 1
    [[ "$first" != 2001 ]] || ((16#$second >= 0x0200)) || return 1
    [[ "$first" != 3fff ]] || ((16#$second >= 0x1000)) || return 1
}

ip_ssl_detect_ipv6() {
    command -v ip > /dev/null 2>&1 || return 0
    local source preferred='' line cidr address expanded label rank i
    local -a fields stable=() privacy=() chosen=()
    local -A seen=()
    # This consults the kernel route table; it sends no packet to the target.
    source=$(ip -6 route get 2606:4700:4700::1111 2> /dev/null | awk '{for(i=1;i<NF;i++)if($i=="src"){print $(i+1);exit}}') || source=''
    if [[ -n "$source" ]]; then preferred=$(ip_ssl_expand_ipv6 "$source") || preferred=''; fi
    while IFS= read -r line; do
        [[ " $line " == *' scope global '* ]] || continue
        case " $line " in
            *' tentative '*|*' optimistic '*|*' deprecated '*|*' dadfailed '*|*' detached '*|*' preferred_lft 0sec '*) continue ;;
        esac
        IFS=' ' read -r -a fields <<< "$line"
        cidr=''
        for ((i=0; i+1<${#fields[@]}; i++)); do
            if [[ "${fields[i]}" == inet6 ]]; then cidr="${fields[i+1]}"; break; fi
        done
        [[ "$cidr" =~ ^([^/]+)/([0-9]{1,3})$ ]] || continue
        ((10#${BASH_REMATCH[2]} <= 128)) || continue
        address="${BASH_REMATCH[1]}"
        ip_ssl_public_ipv6 "$address" || continue
        expanded=$(ip_ssl_expand_ipv6 "$address") || continue
        if [[ -n "${seen[$expanded]:-}" ]]; then
            [[ "${seen[$expanded]}" == temporary && " $line " != *' temporary '* ]] || continue
        fi
        label=stable; rank=1
        if [[ "$expanded" == "$preferred" ]]; then label='default route'; rank=0; fi
        if [[ " $line " == *' temporary '* ]]; then
            seen[$expanded]=temporary
            privacy+=("$rank"$'\t'"$address"$'\t'"temporary")
        else
            seen[$expanded]=stable
            stable+=("$rank"$'\t'"$address"$'\t'"$label")
        fi
    done < <(ip -o -6 addr show up scope global 2> /dev/null || true)
    if ((${#stable[@]})); then chosen=("${stable[@]}"); else chosen=("${privacy[@]}"); fi
    ((${#chosen[@]})) || return 0
    printf '%s\n' "${chosen[@]}" | LC_ALL=C sort -t $'\t' -k1,1n -k2,2 | cut -f2-
}

ip_ssl_select_ipv6() {
    local interactive="$1" configured="${2:-}" row address answer selection i
    local -a candidates=() labels=()
    if [[ -n "$configured" ]]; then
        if ! ip_ssl_public_ipv6 "$configured"; then
            printf "$(t "Invalid public IPv6 in XUI_SSL_IPV6: %s\\n")" "$configured" >&2
            return 1
        fi
        printf '%s\n' "$configured"
        return 0
    fi
    [[ "$interactive" == 1 ]] || return 0
    printf "$(t "Detecting public IPv6 addresses...\\n")" >&2
    while IFS=$'\t' read -r address row; do
        [[ -n "$address" ]] || continue
        candidates+=("$address"); labels+=("$row")
    done < <(ip_ssl_detect_ipv6)
    address=''
    if ((${#candidates[@]} == 1)); then
        address="${candidates[0]}"
        printf "$(t "\\nDetected IPv6 (%s):\\n%s\\n")" "$(t "${labels[0]}")" "$address" >&2
    elif ((${#candidates[@]} > 1)); then
        printf "$(t "\\nDetected IPv6 candidates:\\n")" >&2
        for ((i=0;i<${#candidates[@]};i++)); do printf '%d) %s (%s)\n' "$((i+1))" "${candidates[i]}" "$(t "${labels[i]}")" >&2; done
        while true; do
            printf "$(t "Choose a number, m for manual entry, or Enter to skip: ")" >&2
            IFS= read -r selection || selection=''
            [[ -n "$selection" ]] || return 0
            [[ "$selection" != m && "$selection" != M ]] || break
            if [[ "$selection" =~ ^[0-9]{1,5}$ ]] && ((10#$selection >= 1 && 10#$selection <= ${#candidates[@]})); then
                address="${candidates[10#$selection-1]}"; break
            fi
            printf "$(t "Invalid selection.\\n")" >&2
        done
    else
        printf "$(t "No suitable public IPv6 address was detected.\\n")" >&2
    fi
    if [[ -n "$address" ]]; then
        if [[ "${labels[*]}" == *temporary* ]]; then
            printf "$(t "Temporary IPv6 addresses can change; renewal requires this address to remain reachable.\\n")" >&2
        fi
        while true; do
            printf "$(t "Include %s in the SSL certificate? [y/N]: ")" "$address" >&2
            IFS= read -r answer || answer=''
            case "$answer" in
                y|Y) printf '%s\n' "$address"; return 0 ;;
                n|N|'') break ;;
                *) printf "$(t "Please answer y or n.\\n")" >&2 ;;
            esac
        done
    fi
    while true; do
        printf "$(t "Enter a public IPv6 address manually or press Enter to skip: ")" >&2
        IFS= read -r address || address=''
        address="${address#"${address%%[![:space:]]*}"}"
        address="${address%"${address##*[![:space:]]}"}"
        [[ -n "$address" ]] || return 0
        if ip_ssl_public_ipv6 "$address"; then printf '%s\n' "$address"; return 0; fi
        printf "$(t "Invalid public IPv6 address. Enter one address, without a subnet or zone ID.\\n")" >&2
    done
}

ip_ssl_dual_stack_probe() (
    local port="$1" probe_dir pid4='' pid6='' attempt body4 body6 serve
    local marker="xui-acme-$$-$RANDOM"
    [[ "$port" =~ ^[0-9]{1,5}$ ]] && ((10#$port >= 1 && 10#$port <= 65535)) || return 1
    command -v socat > /dev/null 2>&1 && command -v curl > /dev/null 2>&1 || return 1
    probe_dir=$(mktemp -d) || return 1
    trap '[[ -z "$pid4" ]] || { kill "$pid4" 2>/dev/null || true; wait "$pid4" 2>/dev/null || true; }; [[ -z "$pid6" ]] || { kill "$pid6" 2>/dev/null || true; wait "$pid6" 2>/dev/null || true; }; rm -rf -- "$probe_dir"' EXIT
    serve="sleep 0.1; echo 'HTTP/1.0 200 OK'; echo 'Content-Length\: ${#marker}'; echo ''; printf '%s' '$marker'"
    socat "TCP4-LISTEN:$port,crlf,reuseaddr,fork" "SYSTEM:$serve" > /dev/null 2>"$probe_dir/v4.log" &
    pid4=$!
    socat "TCP6-LISTEN:$port,crlf,reuseaddr,fork,ipv6only=1" "SYSTEM:$serve" > /dev/null 2>"$probe_dir/v6.log" &
    pid6=$!
    for ((attempt=0;attempt<10;attempt++)); do
        body4=$(curl --noproxy '*' -4 --silent --fail --connect-timeout 1 --max-time 2 "http://127.0.0.1:$port/" 2> /dev/null) || body4=''
        body6=$(curl --noproxy '*' -6 --silent --fail -g --connect-timeout 1 --max-time 2 "http://[::1]:$port/" 2> /dev/null) || body6=''
        [[ "$body4" != "$marker" || "$body6" != "$marker" ]] || return 0
        if ! kill -0 "$pid4" 2> /dev/null || ! kill -0 "$pid6" 2> /dev/null; then break; fi
        sleep 0.1
    done
    return 1
)

ip_ssl_prepare_listener() {
    local acme="$1" port="$2" ipv6="${3:-}" line version='' major minor patch
    IP_SSL_LISTEN_ARGS=(--listen-v4)
    [[ -n "$ipv6" ]] || return 0
    while IFS= read -r line; do
        if [[ "$line" =~ ^v?([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})($|[^0-9]) ]]; then
            major="${BASH_REMATCH[1]}"; minor="${BASH_REMATCH[2]}"; patch="${BASH_REMATCH[3]}"
            if ((10#$major > 3 || (10#$major == 3 && (10#$minor > 1 || (10#$minor == 1 && 10#$patch >= 5))))); then version=1; fi
            break
        fi
    done < <("$acme" --version 2> /dev/null)
    if [[ -z "$version" ]]; then
        printf "$(t "Dual-stack IP certificates require acme.sh 3.1.5 or newer. Upgrade acme.sh and retry; the confirmed IPv6 was not omitted.\\n")" >&2
        return 1
    fi
    if ! ip_ssl_dual_stack_probe "$port"; then
        printf "$(t "Cannot serve HTTP-01 over both IPv4 and IPv6 on port %s. Check socat, IPv6 support and port conflicts. No certificate request was sent.\\n")" "$port" >&2
        return 1
    fi
    # Consumed as an array by the standalone installer and menu entry points.
    # shellcheck disable=SC2034
    IP_SSL_LISTEN_ARGS=(--listen-v4 --listen-v6)
}

ip_ssl_shell_quote() {
    local value="$1"
    value="${value//\'/\'\\\'\'}"
    printf "'%s'" "$value"
}

ip_ssl_enable_openrc_cron() {
    [[ "$1" == alpine ]] || return 0
    if rc-service crond status >/dev/null 2>&1; then return 0; fi
    if ! rc-update add dcron default || ! rc-service dcron start; then
        printf "$(t "Could not enable the OpenRC cron service for IP certificate renewal.\\n")" >&2
        return 1
    fi
}

# The public paths always resolve through one generation pointer after migration.
ip_ssl_link() {
    # Stage beside current so uutils mv sees both relative links as directories.
    local staged="$1/pending-link" target="$2" link="$3"
    [[ ! -d "$link" || -L "$link" ]] || return 1
    rm -f -- "$staged" &&
        ln -s -- "$target" "$staged" &&
        mv -Tf -- "$staged" "$link"
}

ip_ssl_lock() {
    local dir="$1" state="$1/.xui-ip-ssl"
    command -v flock >/dev/null || { printf "$(t "IP certificates require flock. Install it and retry.\\n")" >&2; return 1; }
    umask 077
    mkdir -p -- "$dir" || return 1
    [[ -d "$dir" && ! -L "$dir" && -O "$dir" ]] || return 1
    chmod go-w -- "$dir" || return 1
    [[ ! -L "$state" ]] && mkdir -p -- "$state" && [[ -O "$state" ]] && chmod 700 -- "$state" || return 1
    exec 9>>"$state/lock" || return 1
    flock -x 9
}

# An old cron can have sourced a legacy config already. Check on both sides
# of retiring its entries. Managed renewals always take the destination lock.
ip_ssl_legacy_busy() {
    local acme="$1" cmdline arg found action
    for cmdline in /proc/[0-9]*/cmdline; do
        [[ -r "$cmdline" ]] || continue
        found=0 action=0
        {
            while IFS= read -r -d '' arg; do
                if [[ "$arg" == "$acme" ]]; then
                    found=1
                elif ((found)); then
                    case "$arg" in
                        --cron|--renew|--renew-all|--renewAll|--renewall|--issue|--install-cert|--installcert|--deploy) action=1 ;;
                    esac
                fi
            done
        } < "$cmdline" 2>/dev/null || continue
        if ((found && action)); then return 0; fi
    done
    return 1
}

ip_ssl_retire_legacy() {
    local state="$1" acme="$2" ipv4="$3" dir="$4" gen="$5" home="$6"
    local entry name conf value destination destinations
    local -a retire=()
    for entry in "$home"/*; do
        [[ -d "$entry" && ! -L "$entry" ]] || continue
        name="${entry##*/}"
        ip_ssl_ipv4 "${name%_ecc}" || continue
        conf="$entry/${name%_ecc}.conf"
        [[ -f "$conf" ]] || continue
        # Retire every legacy IP entry sharing this destination, including an older primary IP.
        destinations=$(sed -n "s/^Le_Real\(FullChain\|Cert\|Key\|CACert\)Path='\(.*\)'$/\2/p" "$conf") || return 1
        while IFS= read -r value; do
            case "${value##*/}" in fullchain.pem|privkey.pem) ;; *) continue ;; esac
            destination=$(cd -P -- "${value%/*}" 2>/dev/null && pwd -P) || continue
            if [[ "$destination" == "$dir" ]]; then
                retire+=("$name")
                break
            fi
        done <<< "$destinations"
    done
    # Retire unfinished orders for this IP. A completed cert without saved
    # destinations may be in use directly by another service.
    for name in "$ipv4" "${ipv4}_ecc"; do
        entry="$home/$name"
        conf="$entry/$ipv4.conf"
        [[ -d "$entry" && ! -L "$entry" ]] || continue
        [[ ! -s "$entry/fullchain.cer" && ! -s "$entry/$ipv4.cer" ]] || continue
        if [[ ! -f "$conf" ]] || ! grep -Eq "^Le_(Real(Cert|Key|CACert|FullChain)Path|(Pre|Post|Renew|Deploy)Hook|ReloadCmd)='[^']+" "$conf"; then
            retire+=("$name")
        fi
    done
    ((${#retire[@]})) || return 0
    # A scheduled runner must be able to restore retired entries after SIGKILL.
    ip_ssl_schedule "$state" "${acme%/*}" || return 1
    if ip_ssl_legacy_busy "$acme"; then
        printf "$(t "Wait for the existing acme.sh command to finish, then retry IP certificate setup.\\n")" >&2
        return 1
    fi
    for name in "${retire[@]}"; do
        [[ -d "$home/$name" ]] || continue
        # Journal before the same-directory rename so a crash can restore it.
        printf '%s\n' "$name" >> "$state/pending/legacy" &&
            mv -T -- "$home/$name" "$home/.xui-retired-$gen-$name" || return 1
    done
    if ip_ssl_legacy_busy "$acme"; then
        printf "$(t "An existing acme.sh command started during migration. Retry IP certificate setup after it exits.\\n")" >&2
        return 1
    fi
}

ip_ssl_recover() {
    local dir="$1" state="$1/.xui-ip-ssl" pending="$1/.xui-ip-ssl/pending"
    local gen home='' current='' entry held file name failed=0 previous=''
    # These directories are unpublished work or journals already detached from recovery.
    if ! rm -rf -- "$state/pending-init" "$state/pending-cleanup"; then
        printf "$(t "Could not remove disposable IP certificate files at %s.\\n")" "$state" >&2
        return 1
    fi
    [[ -e "$pending" || -L "$pending" ]] || return 0
    if [[ ! -d "$pending" || -L "$pending" || ! -f "$pending/generation" ]] ||
        ! IFS= read -r gen < "$pending/generation" || [[ ! "$gen" =~ ^gen\.[a-zA-Z0-9]+$ ]]; then
        printf "$(t "Invalid IP certificate generation journal. Keep recovery files at %s.\\n")" "$pending" >&2
        return 1
    fi
    current=$(readlink -- "$state/current" 2> /dev/null) || current=''
    if [[ -f "$pending/home" ]] && ! IFS= read -r home < "$pending/home"; then
        printf "$(t "Invalid ACME home in the IP certificate journal. Keep recovery files at %s.\\n")" "$pending" >&2
        return 1
    fi

    if [[ "$current" == "$gen" ]]; then
        # Commit is the pointer swap. Never roll back a committed generation.
        if [[ -f "$pending/legacy" ]]; then
            while IFS= read -r entry; do
                ip_ssl_ipv4 "${entry%_ecc}" && [[ -n "$home" ]] &&
                    rm -rf -- "$home/.xui-retired-$gen-$entry" || failed=1
            done < "$pending/legacy"
        fi
        if [[ -f "$state/$gen/previous" ]]; then IFS= read -r previous < "$state/$gen/previous" || failed=1; fi
        for entry in "$state"/gen.*; do
            name="${entry##*/}"
            [[ "$name" != "$gen" && "$name" != "$previous" ]] || continue
            rm -rf -- "$entry" || failed=1
        done
    else
        if [[ -f "$pending/live-changing" ]]; then
            for file in fullchain.pem privkey.pem; do
                if [[ -e "$pending/live/$file" || -L "$pending/live/$file" ]]; then
                    rm -f -- "$pending/restore" &&
                        cp -a -- "$pending/live/$file" "$pending/restore" &&
                        mv -Tf -- "$pending/restore" "$dir/$file" || failed=1
                else
                    rm -f -- "$dir/$file" || failed=1
                fi
            done
        fi
        # Keep stock cron away from the public paths until the original file
        # types are restored. A failed restore may still leave a live alias.
        if ((!failed)) && [[ -f "$pending/legacy" ]]; then
            while IFS= read -r entry; do
                if ! ip_ssl_ipv4 "${entry%_ecc}" || [[ -z "$home" ]]; then failed=1; continue; fi
                held="$home/.xui-retired-$gen-$entry"
                if [[ -e "$held" ]]; then
                    if [[ -e "$home/$entry" || -L "$home/$entry" ]] ||
                        ! mv -T -- "$held" "$home/$entry"; then
                        printf "$(t "ACME recovery copy remains at %s\\n")" "$held" >&2
                        failed=1
                    fi
                elif [[ ! -d "$home/$entry" ]]; then
                    failed=1
                fi
            done < "$pending/legacy"
        fi
        if ((!failed)); then rm -rf -- "${state:?}/${gen:?}" || failed=1; fi
    fi
    if ((failed)); then
        printf "$(t "IP certificate recovery could not complete. Keep recovery files at %s and retry after resolving the error.\\n")" "$pending" >&2
        return 1
    fi
    # Remove the journal from the recovery path before deleting any of its files.
    if ! rm -f -- "$state/pending-link" "$state/staging/fullchain.pem" "$state/staging/privkey.pem" ||
        ! mv -T -- "$pending" "$state/pending-cleanup"; then
        printf "$(t "Could not detach the IP certificate journal at %s\\n")" "$pending" >&2
        return 1
    fi
    if ! rm -rf -- "$state/pending-cleanup"; then
        printf "$(t "Could not remove the disposable IP certificate journal at %s\\n")" "$state/pending-cleanup" >&2
        return 1
    fi
}

ip_ssl_aliases() {
    local dir="$1" state="$1/.xui-ip-ssl" pending="$1/.xui-ip-ssl/pending"
    local file seed
    if [[ -f "$state/current/config" ]]; then
        for file in fullchain.pem privkey.pem; do
            [[ "$(readlink -- "$dir/$file" 2> /dev/null)" == ".xui-ip-ssl/current/$file" ]] || return 1
        done
        return 0
    fi
    # The seed contains the original bytes, so converting either alias first
    # still exposes the same pair. The journal keeps the original file types.
    seed=$(mktemp -d "$state/gen.XXXXXX") || return 1
    for file in fullchain.pem privkey.pem; do
        if [[ -e "$pending/live/$file" || -L "$pending/live/$file" ]]; then
            # Follow the original live symlink relative to its own directory.
            cp -pL -- "$dir/$file" "$seed/$file" || return 1
        fi
    done
    ip_ssl_link "$state" "${seed##*/}" "$state/current" &&
        touch "$pending/live-changing" || return 1
    for file in fullchain.pem privkey.pem; do
        ip_ssl_link "$state" ".xui-ip-ssl/current/$file" "$dir/$file" || return 1
    done
}

ip_ssl_validate_pair() {
    local chain="$1" key="$2" ipv4="$3" ipv6="$4" cert_pub key_pub
    [[ -s "$chain" && -s "$key" ]] &&
        openssl crl2pkcs7 -nocrl -certfile "$chain" -out /dev/null 2> /dev/null &&
        openssl verify -purpose sslserver -untrusted "$chain" -verify_ip "$ipv4" "$chain" >/dev/null 2> /dev/null || return 1
    [[ -z "$ipv6" ]] || openssl verify -purpose sslserver -untrusted "$chain" -verify_ip "$ipv6" "$chain" >/dev/null 2> /dev/null || return 1
    cert_pub=$(openssl x509 -in "$chain" -pubkey -noout 2> /dev/null) &&
        key_pub=$(openssl pkey -in "$key" -passin pass: -pubout 2> /dev/null) &&
        [[ -n "$cert_pub" && "$cert_pub" == "$key_pub" ]]
}

ip_ssl_reload() {
    local gen="$1" reload="$2"
    if sh -c "$reload" 9>&-; then
        rm -f -- "$gen/reload-pending" ||
            printf "$(t "Could not clear the IP certificate reload marker.\\n")" >&2
    else
        printf "$(t "A valid certificate is installed. Panel reload failed and will be retried by the IP certificate job.\\n")" >&2
    fi
}

ip_ssl_schedule() (
    local state="$1" home="$2" command line existing
    [[ "$state" != *[$'\n\r%']* ]] || return 1
    # Different destinations share the user's crontab, but can order and stage in parallel.
    exec 8>>"$home/.xui-ip-crontab.lock" && flock -x 8 || return 1
    command=$(ip_ssl_shell_quote "$state/renew-v1")
    line="19 * * * * $command # x-ui managed IP certificate"
    if ! existing=$(LC_ALL=C crontab -l 2>&1); then
        case "$existing" in
            *"no crontab for "*|*"No such file or directory"*) existing='' ;;
            *) printf "$(t "Could not read crontab: %s\\n")" "$existing" >&2; return 1 ;;
        esac
    fi
    if grep -Fxq -- "$line" <<< "$existing"; then return 0; fi
    { printf '%s\n' "$existing"; printf '%s\n' "$line"; } | crontab -
)

ip_ssl_account_config() (
    local home="$1" cert_home="$2" ACCOUNT_CONF_PATH=''
    # acme.sh sources account.conf after parsing --cert-home, so a saved
    # CERT_HOME overrides the command line. Keep this override private.
    if [[ -f "$home/account.conf" ]]; then
        # shellcheck disable=SC1091
        source "$home/account.conf" || return 1
    fi
    local original="${ACCOUNT_CONF_PATH:-$home/account.conf}"
    if [[ -f "$original" ]]; then cat -- "$original" || return 1; fi
    printf '\nCERT_HOME=%s\n' "$(ip_ssl_shell_quote "$cert_home")"
)

ip_ssl_legacy_home() (
    local home="$1" ACCOUNT_CONF_PATH='' CERT_HOME=''
    if [[ -f "$home/account.conf" ]]; then
        # shellcheck disable=SC1091
        source "$home/account.conf" || return 1
    fi
    if [[ -n "$ACCOUNT_CONF_PATH" && -f "$ACCOUNT_CONF_PATH" ]]; then
        # shellcheck disable=SC1090
        source "$ACCOUNT_CONF_PATH" || return 1
    fi
    printf '%s\n' "${CERT_HOME:-$home}"
)

ip_ssl_transaction() (
    local action="$1" acme="$2" ipv4="$3" ipv6="$4" port="$5" dir="$6" reload="$7"
    local state="$dir/.xui-ip-ssl" pending="$dir/.xui-ip-ssl/pending" home="${acme%/*}"
    local work gen file previous rc legacy_home stage="$state/staging" pending_init="$state/pending-init"
    local -a scope domains=(-d "$ipv4")
    mkdir -- "$pending_init" || return 1
    # Recovery runs under the caller's flock, including on normal exit.
    trap 'rc=$?; ip_ssl_recover "$dir" || rc=1; exit "$rc"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    trap 'exit 129' HUP

    # Publish only a journal with a complete generation record.
    work=$(mktemp -d "$pending_init/gen.XXXXXX") || return 1
    gen="${work##*/}"
    printf '%s\n' "$gen" > "$pending_init/generation" &&
        mkdir -- "$work/acme" "$pending_init/live" &&
        mv -T -- "$pending_init" "$pending" &&
        mv -T -- "$pending/$gen" "$state/$gen" || return 1
    work="$state/$gen"
    if [[ "$action" == issue ]]; then
        legacy_home=$(ip_ssl_legacy_home "$home") || return 1
        [[ "$legacy_home" == /* && "$legacy_home" != *[$'\n\r']* ]] || return 1
        printf '%s\n' "$legacy_home" > "$pending/home" &&
            ip_ssl_retire_legacy "$state" "$acme" "$ipv4" "$dir" "$gen" "$legacy_home" || return 1
    fi
    for file in fullchain.pem privkey.pem; do
        [[ ! -e "$dir/$file" && ! -L "$dir/$file" ]] ||
            cp -a -- "$dir/$file" "$pending/live/$file" || return 1
    done
    if [[ -f "$state/current/config" ]]; then
        previous=$(readlink -- "$state/current" 2> /dev/null) &&
            printf '%s\n' "$previous" > "$work/previous" || return 1
    fi
    if [[ "$action" != issue ]]; then
        cp -a -- "$state/current/acme/." "$work/acme/" || return 1
    fi
    [[ ! -L "$stage" ]] && mkdir -p -- "$stage" && chmod 700 -- "$stage" &&
        rm -f -- "$stage/fullchain.pem" "$stage/privkey.pem" || return 1
    ip_ssl_account_config "$home" "$work/acme" > "$pending/account.conf" || return 1
    scope=(--home "$home" --cert-home "$work/acme" --accountconf "$pending/account.conf")
    # acme.sh saves destinations in single quotes. A fixed private working
    # directory makes relative install paths safe even with a quoted parent.
    cd -- "$state" || return 1
    if [[ "$action" == issue ]]; then
        [[ -z "$ipv6" ]] || domains+=(-d "$ipv6")
        if ! "$acme" --issue "${scope[@]}" "${domains[@]}" --keylength ec-256 --standalone "${IP_SSL_LISTEN_ARGS[@]}" \
            --server letsencrypt --certificate-profile shortlived --days 6 --httpport "$port" --force; then
            printf "$(t "IP certificate issuance failed. Check external port 80 on each selected address.\\n")" >&2
            return 1
        fi
    else
        rc=0
        local -a force=()
        [[ "$action" != renew-force ]] || force=(--force)
        "$acme" --renew "${scope[@]}" -d "$ipv4" --ecc "${force[@]}" || rc=$?
        # acme.sh uses 2 when a certificate is not due for renewal.
        if ((rc == 2)); then return 0; fi
        ((rc == 0)) || return "$rc"
    fi
    # A renewal may already have copied to staging. Require both outputs from
    # this explicit install so an incomplete copy cannot reuse an older file.
    rm -f -- "$stage/fullchain.pem" "$stage/privkey.pem" || return 1
    if ! "$acme" --installcert "${scope[@]}" --ecc -d "$ipv4" --key-file staging/privkey.pem \
        --fullchain-file staging/fullchain.pem --reloadcmd ""; then
        printf "$(t "Could not stage the IP certificate and key.\\n")" >&2
        return 1
    fi
    if ! ip_ssl_validate_pair "$stage/fullchain.pem" "$stage/privkey.pem" "$ipv4" "$ipv6"; then
        printf "$(t "Staged IP certificate failed SAN, validity or private-key checks.\\n")" >&2
        return 1
    fi
    cp -- "$stage/privkey.pem" "$work/privkey.pem" &&
        cp -- "$stage/fullchain.pem" "$work/fullchain.pem" &&
        chmod 600 -- "$work/privkey.pem" && chmod 644 -- "$work/fullchain.pem" &&
        printf 'managed_acme=%q\nmanaged_ipv4=%q\nmanaged_ipv6=%q\nmanaged_reload=%q\n' "$acme" "$ipv4" "$ipv6" "$reload" > "$work/config" &&
        touch "$work/reload-pending" || return 1
    if [[ "$action" == issue ]]; then ip_ssl_schedule "$state" "$home" || return 1; fi
    ip_ssl_aliases "$dir" &&
        ip_ssl_link "$state" "$gen" "$state/current" || return 1
    ip_ssl_reload "$work" "$reload"
)

ip_ssl_scheduled() (
    local dir="$1" state="$1/.xui-ip-ssl" action="${2:-renew}"
    local managed_acme managed_ipv4 managed_ipv6 managed_reload
    ip_ssl_lock "$dir" && ip_ssl_recover "$dir" || return 1
    [[ -f "$state/current/config" ]] || return 0
    # This file is generated with Bash quoting under the private state directory.
    # shellcheck disable=SC1091
    source "$state/current/config" || return 1
    if [[ -f "$state/current/reload-pending" ]]; then ip_ssl_reload "$state/current" "$managed_reload"; fi
    ip_ssl_transaction "$action" "$managed_acme" "$managed_ipv4" "$managed_ipv6" '' "$dir" "$managed_reload"
)

ip_ssl_revoke_managed() (
    local dir="$1" state="$1/.xui-ip-ssl" managed_acme managed_ipv4 gen account
    ip_ssl_lock "$dir" && ip_ssl_recover "$dir" || return 1
    [[ -f "$state/current/config" ]] || return 1
    # shellcheck disable=SC1091
    source "$state/current/config" || return 1
    account=$(mktemp "$state/.account.XXXXXX") || return 1
    trap 'rm -f -- "$account"' EXIT
    ip_ssl_account_config "${managed_acme%/*}" "$state/current/acme" > "$account" || return 1
    "$managed_acme" --revoke --home "${managed_acme%/*}" --cert-home "$state/current/acme" --accountconf "$account" -d "$managed_ipv4" --ecc ||
        printf "$(t "CA revocation failed. Removing local renewal state and files.\\n")" >&2
    # Keep the lock inode and inert scheduled runner for later issuance.
    rm -f -- "$state/current" "$dir/fullchain.pem" "$dir/privkey.pem" || return 1
    for gen in "$state"/gen.*; do rm -rf -- "$gen" || return 1; done
)

ip_ssl_write_runner() {
    local state="$1" temp
    temp=$(mktemp "$state/.runner.XXXXXX") || return 1
    if {
        printf '#!/bin/bash\n# x-ui managed IP certificate deployment v1\n'
        # The OpenRC service commands live in /sbin on Alpine.
        # shellcheck disable=SC2016
        printf 'export PATH="${PATH:+$PATH:}/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"\n'
        printf 'xui_lang=%q\n' "${xui_lang:-en}"
        declare -p _xui_i18n_zh
        declare -f t ip_ssl_ipv4 ip_ssl_shell_quote ip_ssl_link ip_ssl_lock ip_ssl_legacy_busy \
            ip_ssl_retire_legacy ip_ssl_recover ip_ssl_aliases ip_ssl_validate_pair ip_ssl_reload \
            ip_ssl_schedule ip_ssl_account_config ip_ssl_legacy_home ip_ssl_transaction ip_ssl_scheduled
        # shellcheck disable=SC2016
        printf '\nip_ssl_scheduled "$(cd -- "$(dirname -- "$0")/.." && pwd -P)"\n'
    } > "$temp" && chmod 700 -- "$temp" && mv -Tf -- "$temp" "$state/renew-v1"; then
        return 0
    fi
    rm -f -- "$temp" || printf "$(t "Could not remove incomplete renewal helper %s\\n")" "$temp" >&2
    return 1
}

# The renewal job runs the helpers it was written with, so an update has to rewrite it.
ip_ssl_refresh_runner() {
    local state="$1/.xui-ip-ssl"
    [[ ! -f "$state/renew-v1" ]] || ip_ssl_write_runner "$state"
}

ip_ssl_issue_and_install() (
    local acme="$1" ipv4="$2" ipv6="$3" port="$4" dir="$5" reload="$6"
    if ! ip_ssl_ipv4 "$ipv4" || { [[ -n "$ipv6" ]] && ! ip_ssl_public_ipv6 "$ipv6"; }; then
        printf "$(t "Invalid IP certificate identifier; no ACME request was sent.\\n")" >&2
        return 1
    fi
    [[ "$port" =~ ^[0-9]{1,5}$ ]] && ((10#$port >= 1 && 10#$port <= 65535)) || return 1
    [[ "$acme" == /* && "$acme" != *[$'\n\r']* && "$dir" == /* && "$dir" != *[$'\n\r%']* ]] || return 1
    command -v crontab >/dev/null || { printf "$(t "IP certificate renewal requires crontab.\\n")" >&2; return 1; }
    ip_ssl_lock "$dir" && dir=$(cd -- "$dir" && pwd -P) && acme=$(readlink -f -- "$acme") &&
        ip_ssl_recover "$dir" || return 1
    ip_ssl_prepare_listener "$acme" "$port" "$ipv6" &&
        ip_ssl_write_runner "$dir/.xui-ip-ssl" &&
        ip_ssl_transaction issue "$acme" "$ipv4" "$ipv6" "$port" "$dir" "$reload"
)
# END GENERATED IP SSL HELPERS
is_ip() {
    is_ipv4 "$1" || is_ipv6 "$1"
}
is_domain() {
    [[ "$1" =~ ^([A-Za-z0-9](-*[A-Za-z0-9])*\.)+(xn--[a-z0-9]{2,}|[A-Za-z]{2,})$ ]] && return 0 || return 1
}

# acme.sh's standalone server binds IPv4 by default; --listen-v6 makes it
# v6-only, which breaks HTTP-01 validation when the domain's A record points
# at this host's IPv4 (#4994). Only force IPv6 when the host has no global
# IPv4 address at all.
acme_listen_flag() {
    if ip -4 addr show scope global 2> /dev/null | grep -q "inet "; then
        echo ""
    else
        echo "--listen-v6"
    fi
}

# check root
[[ $EUID -ne 0 ]] && LOGE "$(t "ERROR: You must be root to run this script! \\n")" && exit 1

# Check OS and set release variable
if [[ -f /etc/os-release ]]; then
    source /etc/os-release
    release=$ID
elif [[ -f /usr/lib/os-release ]]; then
    source /usr/lib/os-release
    release=$ID
else
    echo "$(t "Failed to check the system OS, please contact the author!")" >&2
    exit 1
fi
echo "$(tf "The OS release is: %s" "$release")"

os_version=""
os_version=$(grep "^VERSION_ID" /etc/os-release | cut -d '=' -f2 | tr -d '"' | tr -d '.')

running_in_docker="false"
if [[ -f /.dockerenv ]] || [[ "${XUI_IN_DOCKER}" == "true" ]]; then
    running_in_docker="true"
fi

# Declare Variables
if [[ "${running_in_docker}" == "true" ]]; then
    xui_folder="${XUI_MAIN_FOLDER:=/app}"
else
    xui_folder="${XUI_MAIN_FOLDER:=/usr/local/x-ui}"
fi
xui_service="${XUI_SERVICE:=/etc/systemd/system}"
ufw_rules_folder="/etc/ufw"
log_folder="${XUI_LOG_FOLDER:=/var/log/x-ui}"
mkdir -p "${log_folder}" 2> /dev/null
iplimit_log_path="${log_folder}/3xipl.log"
iplimit_banned_log_path="${log_folder}/3xipl-banned.log"

confirm() {
    if [[ $# -gt 1 ]]; then
        echo && read -rp "$1 [$(t "Default") $2]: " temp
        if [[ "${temp}" == "" ]]; then
            temp=$2
        fi
    else
        read -rp "$1 [y/n]: " temp
    fi
    if [[ "${temp}" == "y" || "${temp}" == "Y" ]]; then
        return 0
    else
        return 1
    fi
}

confirm_restart() {
    confirm "$(t "Restart the panel, Attention: Restarting the panel will also restart xray")" "y"
    if [[ $? == 0 ]]; then
        restart
    else
        show_menu
    fi
}

before_show_menu() {
    echo && echo -n -e "${yellow}$(t "Press enter to return to the main menu: ")${plain}" && read -r temp
    show_menu
}

install_panel() {
    LOGI "$(t "Note: the install/update script output below is in English.")"
    bash <(curl -Ls https://raw.githubusercontent.com/MHSanaei/3x-ui/main/install.sh)
    if [[ $? == 0 ]]; then
        if [[ $# == 0 ]]; then
            start
        else
            start 0
        fi
    fi
}

# The image owns the panel files, so update.sh and install.sh must not replace them.
refuse_update_in_docker_image() {
    [[ "${XUI_IN_DOCKER:-}" == "true" ]] || return 1
    LOGE "$(t "This panel runs from a Docker image and cannot be updated in place.")"
    LOGI "$(t "Update the image and recreate the container on the host:")"
    LOGI "  docker compose pull && docker compose up -d"
    LOGI "$(t "or, if you build the image from the repository:")"
    LOGI "  git pull && docker compose up -d --build"
    if [[ $# == 0 ]]; then
        before_show_menu
    fi
    return 0
}

update() {
    refuse_update_in_docker_image "$@" && return 1
    confirm "$(t "This function will update all x-ui components to the latest version, and the data will not be lost. Do you want to continue?")" "y"
    if [[ $? != 0 ]]; then
        LOGE "$(t "Cancelled")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    LOGI "$(t "Note: the install/update script output below is in English.")"
    bash <(curl -Ls https://raw.githubusercontent.com/MHSanaei/3x-ui/main/update.sh)
    if [[ $? == 0 ]]; then
        LOGI "$(t "Update is complete, Panel has automatically restarted ")"
        before_show_menu
    fi
}

update_dev() {
    refuse_update_in_docker_image "$@" && return 1
    confirm "$(t "This will update x-ui to the latest DEV commit (the rolling 'dev-latest' build, not a stable release). Your data is preserved. Continue?")" "y"
    if [[ $? != 0 ]]; then
        LOGE "$(t "Cancelled")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    # XUI_UPDATE_TAG tells update.sh to install the dev-latest pre-release
    # instead of the latest stable tag.
    LOGI "$(t "Note: the install/update script output below is in English.")"
    XUI_UPDATE_TAG="dev-latest" bash <(curl -Ls https://raw.githubusercontent.com/MHSanaei/3x-ui/main/update.sh)
    if [[ $? == 0 ]]; then
        LOGI "$(t "Dev update is complete, Panel has automatically restarted ")"
        before_show_menu
    fi
}

replace_xui_script() {
    local url="$1"
    local use_if_modified_since="$2"
    local temp_file="/usr/bin/x-ui-temp.$$"

    rm -f "$temp_file"
    if [[ "$use_if_modified_since" == "true" ]]; then
        curl -fLRo "$temp_file" -z /usr/bin/x-ui "$url"
    else
        curl -fLRo "$temp_file" "$url"
    fi
    if [[ $? != 0 ]]; then
        rm -f "$temp_file"
        return 1
    fi

    if [[ ! -s "$temp_file" ]]; then
        rm -f "$temp_file"
        # -z above means "not modified since /usr/bin/x-ui" rather than a
        # real failure, so an empty download here is success, not an error.
        [[ "$use_if_modified_since" == "true" ]] && return 0
        return 1
    fi

    mv -f "$temp_file" /usr/bin/x-ui
    if [[ $? != 0 ]]; then
        rm -f "$temp_file"
        return 1
    fi
    # The move already landed the new script; a transient chmod failure here
    # shouldn't make callers think the whole replace failed.
    chmod +x /usr/bin/x-ui
    return 0
}

# The menu must match the installed panel, so update it from that release's
# tag; fall back to main only when no script is published for the version.
installed_script_url() {
    local ver
    ver=$("${xui_folder}/x-ui" -v 2> /dev/null | tr -d '[:space:]')
    if [[ "$ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] && curl -fsIL -o /dev/null "https://raw.githubusercontent.com/MHSanaei/3x-ui/v${ver}/x-ui.sh"; then
        echo "https://raw.githubusercontent.com/MHSanaei/3x-ui/v${ver}/x-ui.sh"
    else
        echo -e "$(tf "${yellow}No x-ui.sh published for the installed version (%s), using main${plain}" "${ver:-$(t "unknown")}")" >&2
        echo "https://raw.githubusercontent.com/MHSanaei/3x-ui/main/x-ui.sh"
    fi
}

update_menu() {
    echo -e "$(t "${yellow}Updating Menu${plain}")"
    confirm "$(t "This function will update the menu to the latest changes.")" "y"
    if [[ $? != 0 ]]; then
        LOGE "$(t "Cancelled")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi

    if replace_xui_script "$(installed_script_url)" "false"; then
        chmod +x ${xui_folder}/x-ui.sh 2> /dev/null
        echo -e "$(t "${green}Update successful. The panel has automatically restarted.${plain}")"
        exit 0
    else
        echo -e "$(t "${red}Failed to update the menu.${plain}")"
        return 1
    fi
}

legacy_version() {
    refuse_update_in_docker_image "$@" && return 1
    echo -n "$(t "Enter the panel version (like 2.4.0):")"
    read -r tag_version

    if [ -z "$tag_version" ]; then
        echo "$(t "Panel version cannot be empty. Exiting.")"
        exit 1
    fi
    if [[ ! "$tag_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z]+)*$ ]]; then
        echo -e "$(tf "${red}Invalid panel version format: %s${plain}" "${tag_version}")"
        exit 1
    fi

    echo "$(tf "Downloading and installing panel version %s..." "${tag_version}")"
    LOGI "$(t "Note: the install/update script output below is in English.")"
    bash <(curl -Ls "https://raw.githubusercontent.com/mhsanaei/3x-ui/v${tag_version}/install.sh") "v${tag_version}"
}

# Function to handle the deletion of the script file
delete_script() {
    rm "$0" # Remove the script file itself
    exit 1
}

xui_env_file_path() {
    case "${release}" in
        ubuntu | debian | armbian)
            echo "/etc/default/x-ui"
            ;;
        arch | manjaro | parch | alpine)
            echo "/etc/conf.d/x-ui"
            ;;
        *)
            echo "/etc/sysconfig/x-ui"
            ;;
    esac
}

uninstall() {
    confirm "$(t "Are you sure you want to uninstall the panel? xray will also uninstalled!")" "n"
    if [[ $? != 0 ]]; then
        if [[ $# == 0 ]]; then
            show_menu
        fi
        return 0
    fi

    if [[ $release == "alpine" ]]; then
        rc-service x-ui stop
        rc-update del x-ui
        rm /etc/init.d/x-ui -f
    else
        if [[ -e /etc/systemd/system/3x-ui-pg-maintenance.timer || -e /etc/systemd/system/3x-ui-pg-maintenance.service ]]; then
            if [[ -f /usr/local/x-ui/scripts/install-postgres-maintenance.sh ]]; then
                bash /usr/local/x-ui/scripts/install-postgres-maintenance.sh --uninstall || return 1
            else
                echo "$(t "Remove PostgreSQL maintenance with its host installer before uninstalling x-ui.")" >&2
                return 1
            fi
        fi
        systemctl stop x-ui
        systemctl disable x-ui
        rm ${xui_service}/x-ui.service -f
        # The sandbox drop-in generated by install.sh/update.sh lives beside the
        # unit; leaving it behind would keep an empty x-ui.service.d around and
        # silently re-apply on a later install of another unit of the same name.
        # Local drop-ins the operator added go with it, which is what an
        # uninstall is expected to do.
        rm -rf -- "${xui_service}/x-ui.service.d"
        systemctl daemon-reload
        systemctl reset-failed
    fi

    local panel_used_postgres="false"
    local db_env_file
    db_env_file="$(xui_env_file_path)"
    if [[ -r "$db_env_file" ]] && grep -q '^XUI_DB_TYPE=postgres' "$db_env_file"; then
        panel_used_postgres="true"
    fi

    rm /etc/x-ui/ -rf
    rm ${xui_folder}/ -rf
    rm -f "$db_env_file"

    if [[ "$panel_used_postgres" == "true" ]] && postgresql_installed; then
        purge_postgresql
    fi

    echo ""
    echo -e "$(t "Uninstalled Successfully.\\n")"
    echo "$(t "If you need to install this panel again, you can use below command:")"
    echo -e "${green}bash <(curl -Ls https://raw.githubusercontent.com/mhsanaei/3x-ui/master/install.sh)${plain}"
    echo ""
    # Trap the SIGTERM signal
    trap delete_script SIGTERM
    delete_script
}

reset_user() {
    confirm "$(t "Are you sure to reset the username and password of the panel?")" "n"
    if [[ $? != 0 ]]; then
        if [[ $# == 0 ]]; then
            show_menu
        fi
        return 0
    fi

    read -rp "$(t "Please set the login username [default is a random username]: ")" config_account
    [[ -z $config_account ]] && config_account=$(gen_random_string 10)
    read -rp "$(t "Please set the login password [default is a random password]: ")" config_password
    [[ -z $config_password ]] && config_password=$(gen_random_string 18)

    if [[ -z "${config_account}" || -z "${config_password}" ]]; then
        LOGE "$(t "Failed to reset username and password.")"
        return 1
    fi
    read -rp "$(t "Do you want to disable currently configured two-factor authentication? (y/n): ")" twoFactorConfirm
    if [[ $twoFactorConfirm != "y" && $twoFactorConfirm != "Y" ]]; then
        if ! ${xui_folder}/x-ui setting -username "${config_account}" -password "${config_password}" > /dev/null 2>&1; then
            LOGE "$(t "Failed to reset username and password.")"
            return 1
        fi
    else
        if ! ${xui_folder}/x-ui setting -username "${config_account}" -password "${config_password}" -resetTwoFactor=true > /dev/null 2>&1; then
            LOGE "$(t "Failed to reset username and password.")"
            return 1
        fi
        echo -e "$(t "Two factor authentication has been disabled.")"
    fi

    echo -e "$(tf "Panel login username has been reset to: ${green} %s ${plain}" "${config_account}")"
    echo -e "$(tf "Panel login password has been reset to: ${green} %s ${plain}" "${config_password}")"
    echo -e "$(t "${green} Please use the new login username and password to access the X-UI panel. Also remember them! ${plain}")"
    confirm_restart
}

gen_random_string() {
    local length="$1"
    openssl rand -base64 $((length * 2)) 2> /dev/null \
        | tr -dc 'a-zA-Z0-9' \
        | head -c "$length"
}

normalize_menu_webbasepath() {
    local path="$1" LC_ALL=C
    [[ "$path" =~ ^/?[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*/?$ ]] || return 1
    path="/${path#/}"
    printf '%s/\n' "${path%/}"
}

confirm_menu_webbasepath() {
    local answer
    while true; do
        IFS= read -rp "$1 (y/N): " answer || return 1
        answer="${answer#"${answer%%[![:space:]]*}"}"
        answer="${answer%"${answer##*[![:space:]]}"}"
        case "$answer" in
            [yY] | [yY][eE][sS]) return 0 ;;
            [nN] | [nN][oO] | '') return 1 ;;
            *) echo "$(t "Please answer yes or no (Enter defaults to No).")" >&2 ;;
        esac
    done
}

# The CLI can report database/getter errors with exit status zero. Require one
# absolute, normalized path record and reject reported getter failures as well.
read_menu_webbasepath() {
    local settings path
    settings=$("${xui_folder}/x-ui" setting -show 2>&1) || return 1
    path=$(awk '
        /^(Database initialization failed:|get .* failed, error info:)/ {failed = 1}
        /^webBasePath: / {count++; value = $0; sub(/^webBasePath: /, "", value)}
        END {if (failed || count != 1) exit 1; print value}
    ' <<< "$settings") || return 1
    [[ "$path" == /* && "$path" == */ ]] || return 1
    printf '%s\n' "$path"
}

reset_webbasepath() {
    echo -e "$(t "${yellow}Resetting Web Base Path${plain}")"
    if ! confirm_menu_webbasepath "$(t "Are you sure you want to change the web base path?")"; then
        echo -e "$(t "${yellow}Operation canceled.${plain}")"
        return 0
    fi

    local selection config_webBasePath current_path saved_path settings_output
    echo "$(t "Choose Web Base Path configuration:")"
    echo "$(t "1. Generate a random Web Base Path")"
    echo "$(t "2. Set a custom Web Base Path")"
    echo "$(t "0. Cancel")"
    while true; do
        if ! read -rp "$(t "Please enter your selection [0-2]: ")" selection; then
            echo "$(t "Operation canceled.")"
            return 0
        fi
        case "$selection" in
            1)
                if ! config_webBasePath=$(gen_random_string 18) || [[ ! "$config_webBasePath" =~ ^[A-Za-z0-9]{18}$ ]]; then
                    echo "$(t "Failed to generate a random Web Base Path.")" >&2
                    return 1
                fi
                config_webBasePath=$(normalize_menu_webbasepath "$config_webBasePath") || return 1
                break
                ;;
            2)
                while true; do
                    if ! IFS= read -rp "$(t "Enter your custom Web Base Path: ")" config_webBasePath; then
                        echo "$(t "Operation canceled.")"
                        return 0
                    fi
                    if config_webBasePath=$(normalize_menu_webbasepath "$config_webBasePath"); then
                        break
                    fi
                    echo "$(t "Invalid Web Base Path. Use letters, digits, hyphens or underscores in nonempty segments separated by single slashes.")" >&2
                done
                break
                ;;
            0) echo "$(t "Operation canceled.")"; return 0 ;;
            *) echo "$(t "Invalid selection. Choose 0, 1 or 2.")" >&2 ;;
        esac
    done

    if ! current_path=$(read_menu_webbasepath); then
        echo "$(t "Failed to read the current Web Base Path; no settings changed.")" >&2
        return 1
    fi
    if [[ "$current_path" == "$config_webBasePath" ]]; then
        echo "$(t "No change is necessary; this Web Base Path is already configured.")"
        return 0
    fi
    echo -e "$(tf "Your Web Base Path will be: ${green}%s${plain}" "${config_webBasePath}")"
    if ! confirm_menu_webbasepath "$(t "Apply this Web Base Path?")"; then
        echo "$(t "Operation canceled.")"
        return 0
    fi

    if ! settings_output=$("${xui_folder}/x-ui" setting -webBasePath "${config_webBasePath}" 2>&1) ||
        ! grep -Fxq 'Base URI path set successfully' <<< "$settings_output"; then
        printf '%s\n' "$settings_output" | translate_setting_output >&2
        echo "$(t "Failed to update the Web Base Path; the panel was not restarted.")" >&2
        return 1
    fi
    if ! saved_path=$(read_menu_webbasepath) || [[ "$saved_path" != "$config_webBasePath" ]]; then
        echo "$(t "Could not verify the saved Web Base Path; the panel was not restarted.")" >&2
        return 1
    fi
    echo "$(t "Web Base Path updated successfully.")"
    echo -e "$(tf "${green}Please use %s to access the panel.${plain}" "${config_webBasePath}")"
    restart
}

reset_config() {
    confirm "$(t "Are you sure you want to reset all panel settings, Account data will not be lost, Username and password will not change")" "n"
    if [[ $? != 0 ]]; then
        if [[ $# == 0 ]]; then
            show_menu
        fi
        return 0
    fi
    local reset_output reset_status=0
    reset_output=$(${xui_folder}/x-ui setting -reset 2>&1) || reset_status=$?
    [[ -n "$reset_output" ]] && printf '%s\n' "$reset_output" | translate_setting_output
    if [[ $reset_status -ne 0 ]]; then
        LOGE "$(t "Failed to reset panel settings.")"
        return 1
    fi
    echo -e "$(t "All panel settings have been reset to default.")"
    restart
}

# Sets the caller's server_ip. Fails when the input ends: without a terminal, asking again
# would loop forever.
prompt_server_ipv4() {
    local answer
    while read -rp "$(t "Please enter your server's public IPv4 address: ")" answer; do
        answer="${answer// /}"
        if ip_ssl_ipv4 "$answer"; then
            server_ip="$answer"
            return 0
        fi
        LOGE "$(t "Invalid IPv4 address. Please try again.")"
    done
    echo ""
    LOGE "$(t "No server IP was given.")"
    return 1
}

# The panel binary prints its CLI results in English; translate the fixed
# lines for display only (callers still parse the original keys).
translate_setting_output() {
    if [[ "${xui_lang}" != "zh" ]]; then
        cat
        return
    fi
    sed -e 's/^current panel settings as follows:/当前面板设置如下：/' \
        -e 's/^Panel is secure with SSL$/面板已通过 SSL 保护/' \
        -e 's/^Warning: Panel is not secure with SSL$/警告：面板未通过 SSL 保护/' \
        -e 's/^hasDefaultCredential:/是否仍为默认凭据：/' \
        -e 's/^port:/端口：/' \
        -e 's/^webBasePath:/Web 访问路径：/' \
        -e 's/^Port set successfully: /端口设置成功：/' \
        -e 's/^[Ff]ailed to set port: /设置端口失败：/' \
        -e 's/^Base URI path set successfully$/Web 访问路径设置成功/' \
        -e 's/^Failed to set base URI path: /设置 Web 访问路径失败：/' \
        -e 's/^listen \([^ ]*\) set successfully$/监听地址 \1 设置成功/' \
        -e 's/^failed to set listen IP: /设置监听 IP 失败：/' \
        -e 's/^Settings successfully reset\.$/设置已成功重置。/' \
        -e 's/^Failed to reset settings: /重置设置失败：/' \
        -e 's/^Could not check the inbounds against the default panel ports: /无法检查入站与默认面板端口的冲突：/' \
        -e 's/^Xray will not start until that inbound or the panel uses another port\.$/在该入站或面板改用其他端口之前，Xray 不会启动。/' \
        -e 's/^set certificate public key success$/证书公钥设置成功/' \
        -e 's/^set certificate public key failed: /证书公钥设置失败：/' \
        -e 's/^set certificate private key success$/证书私钥设置成功/' \
        -e 's/^set certificate private key failed: /证书私钥设置失败：/' \
        -e 's/^set certificate for subscription public key success$/订阅证书公钥设置成功/' \
        -e 's/^set certificate for subscription public key failed: /订阅证书公钥设置失败：/' \
        -e 's/^set certificate for subscription private key success$/订阅证书私钥设置成功/' \
        -e 's/^set certificate for subscription private key failed: /订阅证书私钥设置失败：/' \
        -e 's/^both public and private key should be entered\.$/公钥和私钥必须同时填写。/' \
        -e 's/^get current port failed, error info: /获取当前端口失败，错误信息：/' \
        -e 's/^get webBasePath failed, error info: /获取 Web 访问路径失败，错误信息：/' \
        -e 's/^get cert file failed, error info: /获取证书文件失败，错误信息：/' \
        -e 's/^get key file failed, error info: /获取私钥文件失败，错误信息：/' \
        -e 's/^get current user info failed, error info: /获取当前用户信息失败，错误信息：/' \
        -e 's/: true$/： 是/' \
        -e 's/: false$/： 否/' \
        -e 's/^Database initialization failed: /数据库初始化失败：/' \
        -e 's/^cert: /证书文件：/' \
        -e 's/^key: /私钥文件：/' \
        -e 's/^listenIP: /监听 IP：/' \
        -e 's/^Username and password updated successfully$/用户名和密码更新成功/' \
        -e 's/^Two-factor authentication reset successfully$/双因素认证已重置/' \
        -e 's/^settings command failed: /设置命令失败：/' \
        -e 's/^cert command failed: /证书命令失败：/' \
        -e 's/^Dumped /已导出 /' \
        -e 's/^Restored /已恢复 /' \
        -e 's|database maintenance: pid=\([0-9]*\) lock_wait_ms=\([0-9]*\) acquired=\([a-z]*\)|数据库维护：pid=\1 锁等待=\2ms 已获取=\3|' \
        -e 's|database maintenance: pid=\([0-9]*\) database is in use by another process (normally the running panel); using shared access|数据库维护：pid=\1 数据库正被其他进程使用（通常是运行中的面板），使用共享访问|'
}

check_config() {
    local info
    info=$(${xui_folder}/x-ui setting -show 2>&1)
    if [[ $? != 0 ]]; then
        LOGE "$(t "get current settings error, please check logs")"
        show_menu
        return
    fi
    LOGI "$(printf '%s\n' "${info}" | translate_setting_output)"

    local db_env_file
    db_env_file="$(xui_env_file_path)"
    if [[ -r "$db_env_file" ]] && grep -q '^XUI_DB_TYPE=postgres' "$db_env_file"; then
        local dsn
        dsn="$(grep -E '^XUI_DB_DSN=' "$db_env_file" | head -1 | cut -d= -f2-)"
        local dsn_safe
        dsn_safe="$(echo "$dsn" | sed -E 's|(://[^:/@]+:)[^@]+@|\1****@|')"
        echo -e "$(tf "${green}Database: PostgreSQL — %s${plain}" "${dsn_safe}")"
    else
        echo -e "$(t "${green}Database: SQLite (/etc/x-ui/x-ui.db)${plain}")"
    fi

    local existing_webBasePath=$(echo "$info" | grep -Eo 'webBasePath: .+' | awk '{print $2}')
    local existing_port=$(echo "$info" | grep -Eo 'port: .+' | awk '{print $2}')
    local existing_cert=$(${xui_folder}/x-ui setting -getCert 2> /dev/null | grep 'cert:' | awk -F': ' '{print $2}' | tr -d '[:space:]')
    local URL_lists=(
        "https://api4.ipify.org"
        "https://ipv4.icanhazip.com"
        "https://v4.api.ipinfo.io/ip"
        "https://ipv4.myexternalip.com/raw"
        "https://4.ident.me"
        "https://check-host.net/ip"
    )
    local server_ip=""
    for ip_address in "${URL_lists[@]}"; do
        local response=$(curl -s -w "\n%{http_code}" --max-time 3 "${ip_address}" 2> /dev/null)
        local http_code=$(echo "$response" | tail -n1)
        local ip_result=$(echo "$response" | sed '$d' | tr -d '[:space:]"')
        if [[ "${http_code}" == "200" && "${ip_result}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
            server_ip="${ip_result}"
            break
        fi
    done

    if [[ -z "$server_ip" ]]; then
        echo -e "$(t "${yellow}Could not auto-detect server IP from any provider.${plain}")"
        # The settings are still worth showing; only the host in the URL is left to the reader.
        prompt_server_ipv4 || server_ip="SERVER_IP"
    fi

    if [[ -n "$existing_cert" ]]; then
        local domain=$(basename "$(dirname "$existing_cert")")
        # The cert folder name is only the certificate's first domain. A
        # multidomain (SAN) certificate may be served under any name it covers,
        # so read the real names from the certificate itself (#5070).
        local cert_sans=""
        if [[ -f "$existing_cert" ]] && command -v openssl > /dev/null 2>&1; then
            cert_sans=$(openssl x509 -in "$existing_cert" -noout -ext subjectAltName 2> /dev/null \
                | grep -Eo 'DNS:[^,[:space:]]+' | cut -d: -f2)
            if [[ -n "$cert_sans" ]] && ! echo "$cert_sans" | grep -qx "$domain"; then
                domain=$(echo "$cert_sans" | head -n1)
            fi
        fi

        if [[ "$domain" =~ ^[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$ ]]; then
            echo -e "$(tf "${green}Access URL: https://%s:%s%s${plain}" "${domain}" "${existing_port}" "${existing_webBasePath}")"
        else
            echo -e "$(tf "${green}Access URL: https://%s:%s%s${plain}" "${server_ip}" "${existing_port}" "${existing_webBasePath}")"
        fi
        if [[ -n "$cert_sans" && $(echo "$cert_sans" | wc -l) -gt 1 ]]; then
            echo -e "$(tf "${yellow}The certificate also covers:${plain} %s" "$(echo "$cert_sans" | grep -vx "$domain" | tr '\n' ' ')")"
        fi
    else
        echo -e "$(t "${red}⚠ WARNING: No SSL certificate configured!${plain}")"
        echo -e "$(t "${yellow}You can get a Let's Encrypt certificate for your IP address (valid ~6 days, auto-renews).${plain}")"
        read -rp "$(t "Generate SSL certificate for IP now? [y/N]: ")" gen_ssl
        if [[ "$gen_ssl" == "y" || "$gen_ssl" == "Y" ]]; then
            stop 0 > /dev/null 2>&1
            ssl_cert_issue_for_ip
            if [[ $? -eq 0 ]]; then
                echo -e "$(tf "${green}Access URL: https://%s:%s%s${plain}" "${server_ip}" "${existing_port}" "${existing_webBasePath}")"
                # ssl_cert_issue_for_ip already restarts the panel, but ensure it's running
                start 0 > /dev/null 2>&1
            else
                LOGE "$(t "IP certificate setup failed.")"
                echo -e "$(t "${yellow}You can try again via main menu option 20 (SSL Certificate Management).${plain}")"
                start 0 > /dev/null 2>&1
            fi
        else
            echo -e "$(tf "${yellow}Access URL: http://%s:%s%s${plain}" "${server_ip}" "${existing_port}" "${existing_webBasePath}")"
            echo -e "$(t "${yellow}For security, please configure SSL certificate using main menu option 20 (SSL Certificate Management)${plain}")"
        fi
    fi
}

set_port() {
    echo -n "$(t "Enter port number[1-65535]: ")"
    read -r port
    if [[ -z "${port}" ]]; then
        LOGD "$(t "Cancelled")"
        before_show_menu
    elif ! [[ "${port}" =~ ^[0-9]+$ ]] || ((10#${port} < 1 || 10#${port} > 65535)); then
        echo -e "$(t "${red}Invalid port. Please enter a number between 1 and 65535.${plain}")"
        before_show_menu
    else
        local output
        output=$(${xui_folder}/x-ui setting -port "${port}" 2>&1)
        printf '%s\n' "${output}" | translate_setting_output
        # The panel refuses a port one of its own inbounds listens on.
        if ! grep -Fxq "Port set successfully: ${port}" <<< "${output}"; then
            LOGE "$(t "The port was not changed.")"
            before_show_menu
            return
        fi
        echo -e "$(tf "The port is set, Please restart the panel now, and use the new port ${green}%s${plain} to access web panel" "${port}")"
        confirm_restart
    fi
}

start() {
    check_status
    if [[ $? == 0 ]]; then
        echo ""
        LOGI "$(t "Panel is running, No need to start again, If you need to restart, please select restart")"
    else
        if [[ "${running_in_docker}" == "true" ]]; then
            LOGE "$(t "Panel process is not running inside this container.")"
            LOGI "$(t "In Docker the panel is the container's main process. Restart the container to bring it back up:")"
            LOGI "  docker restart <container_name>"
            if [[ $# == 0 ]]; then
                before_show_menu
            fi
            return 0
        fi
        if [[ $release == "alpine" ]]; then
            rc-service x-ui start
        else
            systemctl start x-ui
        fi
        sleep 2
        check_status
        if [[ $? == 0 ]]; then
            LOGI "$(t "x-ui Started Successfully")"
        else
            LOGE "$(t "panel Failed to start, Probably because it takes longer than two seconds to start, Please check the log information later")"
        fi
    fi

    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

stop() {
    check_status
    if [[ $? == 1 ]]; then
        echo ""
        LOGI "$(t "Panel stopped, No need to stop again!")"
    else
        if [[ "${running_in_docker}" == "true" ]]; then
            LOGI "$(t "In Docker the panel runs as the container's main process.")"
            LOGI "$(t "To stop it, stop the container from the host:")"
            LOGI "  docker stop <container_name>"
            if [[ $# == 0 ]]; then
                before_show_menu
            fi
            return 0
        fi
        if [[ $release == "alpine" ]]; then
            rc-service x-ui stop
        else
            systemctl stop x-ui
        fi
        sleep 2
        check_status
        if [[ $? == 1 ]]; then
            LOGI "$(t "x-ui and xray stopped successfully")"
        else
            LOGE "$(t "Panel stop failed, Probably because the stop time exceeds two seconds, Please check the log information later")"
        fi
    fi

    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

restart() {
    if [[ "${running_in_docker}" == "true" ]]; then
        if signal_xui HUP; then
            sleep 1
            signal_xui USR1
            LOGI "$(t "Restart signal sent to the panel and xray-core.")"
        else
            LOGE "$(t "Could not find the running panel process to signal.")"
        fi
        sleep 2
        check_status
        if [[ $? == 0 ]]; then
            LOGI "$(t "x-ui and xray Restarted successfully")"
        else
            LOGE "$(t "Panel restart failed, Please check the log information later")"
        fi
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    if [[ $release == "alpine" ]]; then
        rc-service x-ui restart
    else
        systemctl restart x-ui
    fi
    sleep 2
    check_status
    if [[ $? == 0 ]]; then
        LOGI "$(t "x-ui and xray Restarted successfully")"
    else
        LOGE "$(t "Panel restart failed, Probably because it takes longer than two seconds to start, Please check the log information later")"
    fi
    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

restart_xray() {
    if [[ "${running_in_docker}" == "true" ]]; then
        if signal_xui USR1; then
            LOGI "$(t "xray-core Restart signal sent successfully, Please check the log information to confirm whether xray restarted successfully")"
        else
            LOGE "$(t "Could not find the running panel process to signal.")"
        fi
        sleep 2
        show_xray_status
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    if [[ $release == "alpine" ]]; then
        rc-service x-ui reload
    else
        systemctl reload x-ui
    fi
    LOGI "$(t "xray-core Restart signal sent successfully, Please check the log information to confirm whether xray restarted successfully")"
    sleep 2
    show_xray_status
    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

status() {
    if [[ "${running_in_docker}" == "true" ]]; then
        show_status
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    LOGI "$(t "Panel service status (systemd output below is in English):")"
    if [[ $release == "alpine" ]]; then
        rc-service x-ui status
    else
        systemctl status x-ui -l --no-pager
    fi
    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

enable() {
    if [[ "${running_in_docker}" == "true" ]]; then
        LOGI "$(t "Autostart is controlled by the Docker restart policy (e.g. 'restart: unless-stopped' in docker-compose.yml).")"
        LOGI "$(t "There is no service to enable inside the container.")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    if [[ $release == "alpine" ]]; then
        rc-update add x-ui default
    else
        systemctl enable x-ui > /dev/null 2>&1
    fi
    if [[ $? == 0 ]]; then
        LOGI "$(t "x-ui Set to boot automatically on startup successfully")"
    else
        LOGE "$(t "x-ui Failed to set Autostart")"
    fi

    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

disable() {
    if [[ "${running_in_docker}" == "true" ]]; then
        LOGI "$(t "Autostart is controlled by the Docker restart policy (e.g. 'restart: unless-stopped' in docker-compose.yml).")"
        LOGI "$(t "Set 'restart: no' for the container on the host to disable autostart.")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 0
    fi
    if [[ $release == "alpine" ]]; then
        rc-update del x-ui
    else
        systemctl disable x-ui > /dev/null 2>&1
    fi
    if [[ $? == 0 ]]; then
        LOGI "$(t "x-ui Autostart Cancelled successfully")"
    else
        LOGE "$(t "x-ui Failed to cancel autostart")"
    fi

    if [[ $# == 0 ]]; then
        before_show_menu
    fi
}

show_log() {
    if [[ $release == "alpine" ]]; then
        echo -e "$(t "${green}\\t1.${plain} Debug Log")"
        echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
        read -rp "$(t "Choose an option: ")" choice

        case "$choice" in
            0)
                show_menu
                ;;
            1)
                grep -F 'x-ui[' /var/log/messages
                if [[ $# == 0 ]]; then
                    before_show_menu
                fi
                ;;
            *)
                echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
                show_log
                ;;
        esac
    else
        echo -e "$(t "${green}\\t1.${plain} Debug Log")"
        echo -e "$(t "${green}\\t2.${plain} Clear All logs")"
        echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
        read -rp "$(t "Choose an option: ")" choice

        case "$choice" in
            0)
                show_menu
                ;;
            1)
                if command -v journalctl > /dev/null 2>&1; then
                    journalctl -u x-ui -e --no-pager -f -p debug
                else
                    LOGE "$(t "journalctl is not available on this system, so panel logs cannot be shown here.")"
                fi
                if [[ $# == 0 ]]; then
                    before_show_menu
                fi
                ;;
            2)
                if command -v journalctl > /dev/null 2>&1 && sudo journalctl --rotate > /dev/null 2>&1 && sudo journalctl --vacuum-time=1s > /dev/null 2>&1; then
                    echo "$(t "All Logs cleared.")"
                    restart
                else
                    LOGE "$(t "Failed to clear logs.")"
                fi
                ;;
            *)
                echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
                show_log
                ;;
        esac
    fi
}

bbr_menu() {
    echo -e "$(t "${green}\\t1.${plain} Enable BBR")"
    echo -e "$(t "${green}\\t2.${plain} Disable BBR")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
    read -rp "$(t "Choose an option: ")" choice
    case "$choice" in
        0)
            show_menu
            ;;
        1)
            enable_bbr
            bbr_menu
            ;;
        2)
            disable_bbr
            bbr_menu
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            bbr_menu
            ;;
    esac
}

disable_bbr() {

    if [[ $(sysctl -n net.ipv4.tcp_congestion_control 2> /dev/null) != "bbr" ]] || [[ ! $(sysctl -n net.core.default_qdisc 2> /dev/null) =~ ^(fq|cake)$ ]]; then
        echo -e "$(t "${yellow}BBR is not currently enabled.${plain}")"
        before_show_menu
    fi

    if [ -f "/etc/sysctl.d/99-bbr-x-ui.conf" ]; then
        old_settings=$(head -1 /etc/sysctl.d/99-bbr-x-ui.conf | tr -d '#')
        # sysctl -w already restores the live values, so no `sysctl --system`
        # afterwards — it would re-apply every sysctl file on the host and
        # surface unrelated errors from the distro's own defaults (see issue #5160)
        sysctl -w net.core.default_qdisc="${old_settings%:*}" 2> /dev/null
        sysctl -w net.ipv4.tcp_congestion_control="${old_settings#*:}" 2> /dev/null
        rm /etc/sysctl.d/99-bbr-x-ui.conf
    else
        # Replace BBR with CUBIC configurations
        if [ -f "/etc/sysctl.conf" ]; then
            sed -i 's/net.core.default_qdisc=fq/net.core.default_qdisc=pfifo_fast/' /etc/sysctl.conf
            sed -i 's/net.ipv4.tcp_congestion_control=bbr/net.ipv4.tcp_congestion_control=cubic/' /etc/sysctl.conf
            sysctl -p 2> /dev/null
        fi
    fi

    if [[ $(sysctl -n net.ipv4.tcp_congestion_control 2> /dev/null) != "bbr" ]]; then
        echo -e "$(t "${green}BBR has been replaced with CUBIC successfully.${plain}")"
    else
        echo -e "$(t "${red}Failed to replace BBR with CUBIC. Please check your system configuration.${plain}")"
    fi
}

enable_bbr() {
    if [[ $(sysctl -n net.ipv4.tcp_congestion_control 2> /dev/null) == "bbr" ]] && [[ $(sysctl -n net.core.default_qdisc 2> /dev/null) =~ ^(fq|cake)$ ]]; then
        echo -e "$(t "${green}BBR is already enabled!${plain}")"
        before_show_menu
    fi

    # Enable BBR
    if [ -d "/etc/sysctl.d/" ]; then
        {
            echo "#$(sysctl -n net.core.default_qdisc 2> /dev/null):$(sysctl -n net.ipv4.tcp_congestion_control 2> /dev/null)"
            echo "net.core.default_qdisc = fq"
            echo "net.ipv4.tcp_congestion_control = bbr"
        } > "/etc/sysctl.d/99-bbr-x-ui.conf"
        if [ -f "/etc/sysctl.conf" ]; then
            # Backup old settings from sysctl.conf, if any
            sed -i 's/^net.core.default_qdisc/# &/' /etc/sysctl.conf
            sed -i 's/^net.ipv4.tcp_congestion_control/# &/' /etc/sysctl.conf
        fi
        # Apply only our config file; `sysctl --system` would re-apply every
        # sysctl file on the host and surface unrelated errors from the distro's
        # own defaults (see issue #5160)
        sysctl -p /etc/sysctl.d/99-bbr-x-ui.conf 2> /dev/null
    else
        sed -i '/net.core.default_qdisc/d' /etc/sysctl.conf
        sed -i '/net.ipv4.tcp_congestion_control/d' /etc/sysctl.conf
        echo "net.core.default_qdisc=fq" | tee -a /etc/sysctl.conf > /dev/null
        echo "net.ipv4.tcp_congestion_control=bbr" | tee -a /etc/sysctl.conf > /dev/null
        sysctl -p 2> /dev/null
    fi

    # Verify that BBR is enabled
    if [[ $(sysctl -n net.ipv4.tcp_congestion_control 2> /dev/null) == "bbr" ]]; then
        echo -e "$(t "${green}BBR has been enabled successfully.${plain}")"
    else
        echo -e "$(t "${red}Failed to enable BBR. Please check your system configuration.${plain}")"
    fi
}

update_shell() {
    if replace_xui_script "$(installed_script_url)" "true"; then
        LOGI "$(t "Upgrade script succeeded, Please rerun the script")"
        before_show_menu
    else
        echo ""
        LOGE "$(t "Failed to download script, Please check whether the machine can connect Github")"
        before_show_menu
    fi
}

xui_pid() {
    ps -ef 2> /dev/null | grep -F "${xui_folder}/x-ui" | grep -v grep | awk 'NR==1 {print $1}'
}

signal_xui() {
    local sig="$1" pid
    pid="$(xui_pid)"
    if [[ -z "${pid}" ]]; then
        return 1
    fi
    kill -"${sig}" "${pid}" 2> /dev/null
}

# 0: running, 1: not running, 2: not installed
check_status() {
    if [[ "${running_in_docker}" == "true" ]]; then
        if [[ ! -x "${xui_folder}/x-ui" ]]; then
            return 2
        fi
        if [[ -n "$(xui_pid)" ]]; then
            return 0
        else
            return 1
        fi
    fi
    if [[ $release == "alpine" ]]; then
        if [[ ! -f /etc/init.d/x-ui ]]; then
            return 2
        fi
        if [[ $(rc-service x-ui status 2> /dev/null | grep -F 'status: started' -c) == 1 ]]; then
            return 0
        else
            return 1
        fi
    else
        if [[ ! -f ${xui_service}/x-ui.service ]]; then
            return 2
        fi
        temp=$(systemctl show --property=SubState x-ui 2> /dev/null)
        temp=${temp#SubState=}
        if [[ "${temp}" == "running" ]]; then
            return 0
        else
            return 1
        fi
    fi
}

check_enabled() {
    if [[ $release == "alpine" ]]; then
        if [[ $(rc-update show 2> /dev/null | grep -F 'x-ui' | grep default -c) == 1 ]]; then
            return 0
        else
            return 1
        fi
    else
        temp=$(systemctl is-enabled x-ui 2> /dev/null)
        if [[ "${temp}" == "enabled" ]]; then
            return 0
        else
            return 1
        fi
    fi
}

check_uninstall() {
    check_status
    if [[ $? != 2 ]]; then
        echo ""
        LOGE "$(t "Panel installed, Please do not reinstall")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 1
    else
        return 0
    fi
}

check_install() {
    check_status
    if [[ $? == 2 ]]; then
        echo ""
        LOGE "$(t "Please install the panel first")"
        if [[ $# == 0 ]]; then
            before_show_menu
        fi
        return 1
    else
        return 0
    fi
}

show_status() {
    check_status
    case $? in
        0)
            echo -e "$(t "Panel state:") ${green}$(t "Running")${plain}"
            show_enable_status
            ;;
        1)
            echo -e "$(t "Panel state:") ${yellow}$(t "Not Running")${plain}"
            show_enable_status
            ;;
        2)
            echo -e "$(t "Panel state:") ${red}$(t "Not Installed")${plain}"
            ;;
    esac
    show_xray_status
    show_mtproto_status
}

show_enable_status() {
    if [[ "${running_in_docker}" == "true" ]]; then
        echo -e "$(t "Start automatically:") ${green}$(t "Managed by Docker")${plain}"
        return
    fi
    check_enabled
    if [[ $? == 0 ]]; then
        echo -e "$(t "Start automatically:") ${green}$(t "Yes")${plain}"
    else
        echo -e "$(t "Start automatically:") ${red}$(t "No")${plain}"
    fi
}

check_xray_status() {
    count=$(ps -ef | grep "xray-linux" | grep -v "grep" | wc -l)
    if [[ count -ne 0 ]]; then
        return 0
    else
        return 1
    fi
}

show_xray_status() {
    check_xray_status
    if [[ $? == 0 ]]; then
        echo -e "$(t "xray state:") ${green}$(t "Running")${plain}"
    else
        echo -e "$(t "xray state: ${red}Not Running${plain}")"
    fi
}

# show_mtproto_status reports each mtproto inbound's mtg sidecar (one process per
# inbound, run outside xray). Silent when no mtproto inbound is configured.
show_mtproto_status() {
    local cfg_dir="${xui_folder}/bin/mtproto"
    local cfgs=()
    if [[ -d "${cfg_dir}" ]]; then
        for f in "${cfg_dir}"/mtg-*.toml; do
            [[ -e "$f" ]] && cfgs+=("$f")
        done
    fi
    [[ ${#cfgs[@]} -eq 0 ]] && return

    local running
    running=$(ps -ef | grep "mtg-linux" | grep -v "grep" | grep -oE 'mtg-[0-9]+\.toml')
    for f in "${cfgs[@]}"; do
        local name id bind
        name=$(basename "$f")
        id=$(echo "${name}" | sed -E 's/mtg-([0-9]+)\.toml/\1/')
        bind=$(grep -E '^[[:space:]]*bind-to' "$f" | head -1 | cut -d'"' -f2)
        if echo "${running}" | grep -qx "${name}"; then
            echo -e "$(tf "mtproto inbound %s (%s): ${green}Running${plain}" "${id}" "${bind}")"
        else
            echo -e "$(tf "mtproto inbound %s (%s): ${red}Not Running${plain}" "${id}" "${bind}")"
        fi
    done
}

ufw_require_installed() {
    if command -v ufw > /dev/null 2>&1; then
        return 0
    fi
    echo -e "$(t "${yellow}ufw is not installed. Install the firewall first (option 1).${plain}")"
    return 1
}

firewall_menu() {
    echo -e "$(t "${green}\\t1.${plain} ${green}Install${plain} Firewall")"
    echo -e "$(t "${green}\\t2.${plain} Port List [numbered]")"
    echo -e "$(t "${green}\\t3.${plain} ${green}Open${plain} Ports")"
    echo -e "$(t "${green}\\t4.${plain} ${red}Delete${plain} Ports from List")"
    echo -e "$(t "${green}\\t5.${plain} ${green}Enable${plain} Firewall")"
    echo -e "$(t "${green}\\t6.${plain} ${red}Disable${plain} Firewall")"
    echo -e "$(t "${green}\\t7.${plain} Firewall Status")"
    echo -e "$(t "${green}\\t8.${plain} Allow/Block Ping (ICMP)")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
    read -rp "$(t "Choose an option: ")" choice
    case "$choice" in
        0)
            show_menu
            ;;
        1)
            install_firewall
            firewall_menu
            ;;
        2)
            ufw_require_installed && ufw status numbered
            firewall_menu
            ;;
        3)
            ufw_require_installed && open_ports
            firewall_menu
            ;;
        4)
            ufw_require_installed && delete_ports
            firewall_menu
            ;;
        5)
            if ufw_require_installed && confirm "$(t "Enable the firewall now? Existing SSH connections may be affected if SSH is not allowed.")" "n"; then
                ufw --force enable
            fi
            firewall_menu
            ;;
        6)
            ufw_require_installed && ufw disable
            firewall_menu
            ;;
        7)
            ufw_require_installed && ufw status verbose
            firewall_menu
            ;;
        8)
            toggle_ping
            firewall_menu
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            firewall_menu
            ;;
    esac
}

install_firewall() {
    if ! command -v ufw &> /dev/null; then
        echo "$(t "ufw firewall is not installed. Installing now...")"
        if command -v apt-get > /dev/null 2>&1; then
            apt-get update
            apt-get install -y ufw
        fi
        if ! command -v ufw > /dev/null 2>&1; then
            LOGE "$(t "ufw could not be installed. Please install it manually.")"
            return 1
        fi
    else
        echo "$(t "ufw firewall is already installed")"
    fi

    # Check if the firewall is inactive
    if LC_ALL=C ufw status 2> /dev/null | grep -q "Status: active"; then
        echo "$(t "Firewall is already active")"
    else
        echo "$(t "Activating firewall...")"
        # Open the necessary ports
        ufw allow ssh
        ufw allow http
        ufw allow https
        ufw allow 2053/tcp #webPort
        ufw allow 2096/tcp #subport

        # Enable the firewall
        ufw --force enable
    fi
}

valid_port_list() {
    local item start end
    IFS=',' read -ra _items <<< "$1"
    for item in "${_items[@]}"; do
        if [[ $item == *-* ]]; then
            start=${item%%-*}; end=${item##*-}
            [[ $start =~ ^[0-9]+$ && $end =~ ^[0-9]+$ ]] || return 1
            ((10#$start >= 1 && 10#$end <= 65535 && 10#$start <= 10#$end)) || return 1
        else
            [[ $item =~ ^[0-9]+$ ]] || return 1
            ((10#$item >= 1 && 10#$item <= 65535)) || return 1
        fi
    done
}

open_ports() {
    # Prompt the user to enter the ports they want to open
    read -rp "$(t "Enter the ports you want to open (e.g. 80,443,2053 or range 400-500): ")" ports

    # Check if the input is valid
    if ! [[ $ports =~ ^([0-9]+|[0-9]+-[0-9]+)(,([0-9]+|[0-9]+-[0-9]+))*$ ]]; then
        echo "$(t "Error: Invalid input. Please enter a comma-separated list of ports or a range of ports (e.g. 80,443,2053 or 400-500).")" >&2
        exit 1
    fi
    if ! valid_port_list "$ports"; then
        echo "$(t "Error: Port numbers must be between 1 and 65535, and ranges must not be reversed.")" >&2
        exit 1
    fi

    # Open the specified ports using ufw
    IFS=',' read -ra PORT_LIST <<< "$ports"
    for port in "${PORT_LIST[@]}"; do
        if [[ $port == *-* ]]; then
            # Split the range into start and end ports
            start_port=$(echo $port | cut -d'-' -f1)
            end_port=$(echo $port | cut -d'-' -f2)
            # Open the port range
            ufw allow $start_port:$end_port/tcp
            ufw allow $start_port:$end_port/udp
        else
            # Open the single port
            ufw allow "$port"
        fi
    done

    # Confirm that the ports are opened
    echo "$(t "Opened the specified ports:")"
    for port in "${PORT_LIST[@]}"; do
        if [[ $port == *-* ]]; then
            start_port=$(echo $port | cut -d'-' -f1)
            end_port=$(echo $port | cut -d'-' -f2)
            # Check if the port range has been successfully opened
            (ufw status | grep -q "$start_port:$end_port") && echo "$start_port-$end_port"
        else
            # Check if the individual port has been successfully opened
            (ufw status | grep -q "$port") && echo "$port"
        fi
    done
}

delete_ports() {
    # Display current rules with numbers
    echo "$(t "Current UFW rules:")"
    ufw status numbered

    # Ask the user how they want to delete rules
    echo "$(t "Do you want to delete rules by:")"
    echo "$(t "1) Rule numbers")"
    echo "$(t "2) Ports")"
    read -rp "$(t "Enter your choice (1 or 2): ")" choice

    if [[ $choice == 1 ]]; then
        # Deleting by rule numbers
        read -rp "$(t "Enter the rule numbers you want to delete (1, 2, etc.): ")" rule_numbers

        # Validate the input
        if ! [[ $rule_numbers =~ ^([0-9]+)(,[0-9]+)*$ ]]; then
            echo "$(t "Error: Invalid input. Please enter a comma-separated list of rule numbers.")" >&2
            exit 1
        fi

        # Split numbers into an array
        IFS=',' read -ra RULE_NUMBERS <<< "$rule_numbers"
        if confirm "$(t "Delete the selected firewall rules?")" "n"; then
            for rule_number in "${RULE_NUMBERS[@]}"; do
                ufw --force delete "$rule_number" || echo "$(tf "Failed to delete rule number %s" "$rule_number")"
            done
        fi

        echo "$(t "Selected rules have been deleted.")"

    elif [[ $choice == 2 ]]; then
        # Deleting by ports
        read -rp "$(t "Enter the ports you want to delete (e.g. 80,443,2053 or range 400-500): ")" ports

        # Validate the input
        if ! [[ $ports =~ ^([0-9]+|[0-9]+-[0-9]+)(,([0-9]+|[0-9]+-[0-9]+))*$ ]]; then
            echo "$(t "Error: Invalid input. Please enter a comma-separated list of ports or a range of ports (e.g. 80,443,2053 or 400-500).")" >&2
            exit 1
        fi

        # Split ports into an array
        IFS=',' read -ra PORT_LIST <<< "$ports"
        for port in "${PORT_LIST[@]}"; do
            if [[ $port == *-* ]]; then
                # Split the port range
                start_port=$(echo $port | cut -d'-' -f1)
                end_port=$(echo $port | cut -d'-' -f2)
                # Delete the port range
                ufw delete allow $start_port:$end_port/tcp
                ufw delete allow $start_port:$end_port/udp
            else
                # Delete a single port
                ufw delete allow "$port"
            fi
        done

        # Confirmation of deletion
        echo "$(t "Deleted the specified ports:")"
        for port in "${PORT_LIST[@]}"; do
            if [[ $port == *-* ]]; then
                start_port=$(echo $port | cut -d'-' -f1)
                end_port=$(echo $port | cut -d'-' -f2)
                # Check if the port range has been deleted
                (ufw status | grep -q "$start_port:$end_port") || echo "$start_port-$end_port"
            else
                # Check if the individual port has been deleted
                (ufw status | grep -q "$port") || echo "$port"
            fi
        done
    else
        echo "$(t "${red}Error:${plain} Invalid choice. Please enter 1 or 2.")" >&2
        exit 1
    fi
}

# ufw has no command for ping: the echo-request rules in its before.rules
# files accept it, so toggling ping flips their target between ACCEPT and DROP.
ufw_ping_rule() {
    case "$1" in
        before.rules) echo "-A ufw-before-input -p icmp --icmp-type echo-request -j" ;;
        before6.rules) echo "-A ufw6-before-input -p icmpv6 --icmpv6-type echo-request -j" ;;
    esac
}

# Prints ACCEPT or DROP for the echo-request rule in the given rules file.
ufw_ping_target() {
    local rule
    rule=$(ufw_ping_rule "$1")
    grep -E "^${rule} (ACCEPT|DROP)[[:space:]]*$" "${ufw_rules_folder}/$1" 2>/dev/null | head -n 1 | awk '{print $NF}'
}

toggle_ping() {
    if ! command -v ufw &>/dev/null || [[ ! -f "${ufw_rules_folder}/before.rules" ]]; then
        LOGE "$(t "ufw is not installed. Install the firewall first (option 1).")"
        return 1
    fi
    local current
    current=$(ufw_ping_target before.rules)
    if [[ -z "${current}" ]]; then
        LOGE "$(tf "No echo-request rule found in %s/before.rules, so it was left unchanged." "${ufw_rules_folder}")"
        return 1
    fi

    local target
    if [[ "${current}" == "ACCEPT" ]]; then
        echo "$(t "The server currently answers ping.")"
        confirm "$(t "Block ping (ICMP echo requests) on IPv4 and IPv6?")" "n" || return 0
        target="DROP"
    else
        echo "$(t "The server currently ignores ping.")"
        confirm "$(t "Allow ping (ICMP echo requests) on IPv4 and IPv6?")" "n" || return 0
        target="ACCEPT"
    fi

    local file rule failed=0
    for file in before.rules before6.rules; do
        [[ -f "${ufw_rules_folder}/${file}" ]] || continue
        rule=$(ufw_ping_rule "${file}")
        # -i.bak, not a bare -i: BSD sed takes the argument after -i as the backup suffix.
        sed -E -i.bak "s/^(${rule}) (ACCEPT|DROP)([[:space:]]*)$/\1 ${target}\3/" "${ufw_rules_folder}/${file}"
        rm -f "${ufw_rules_folder}/${file}.bak"
        if [[ "$(ufw_ping_target "${file}")" != "${target}" ]]; then
            LOGE "$(tf "Could not update the echo-request rule in %s/%s." "${ufw_rules_folder}" "${file}")"
            failed=1
        fi
    done

    # ufw translates its status line, so read it in the C locale.
    if grep -q "Status: active" <<<"$(LC_ALL=C ufw status)"; then
        if ! ufw reload; then
            LOGE "$(t "ufw reload failed. The rules files are updated, but the running firewall still uses the old rule.")"
            return 1
        fi
    else
        echo "$(t "The firewall is not active, so the change applies once it is enabled.")"
    fi
    [[ ${failed} == 0 ]] || return 1
    if [[ "${target}" == "DROP" ]]; then
        LOGI "$(t "Ping is now blocked.")"
    else
        LOGI "$(t "Ping is now allowed.")"
    fi
}

update_all_geofiles() {
    local failed=0
    update_geofiles "main" || failed=1
    update_geofiles "IR" || failed=1
    update_geofiles "RU" || failed=1
    return $failed
}

update_geofiles() {
    case "${1}" in
        "main")
            dat_files=(geoip geosite)
            dat_source="Loyalsoldier/v2ray-rules-dat"
            ;;
        "IR")
            dat_files=(geoip_IR geosite_IR)
            dat_source="FDeghy/Iran-v2ray-rules"
            ;;
        "RU")
            dat_files=(geoip_RU geosite_RU)
            dat_source="runetfreedom/russia-v2ray-rules-dat"
            ;;
        *)
            echo -e "$(tf "${red}update_geofiles: unknown dataset '%s'${plain}" "${1}")"
            return 1
            ;;
    esac
    local failed=0 http_code
    for dat in "${dat_files[@]}"; do
        # Remove suffix for remote filename (e.g., geoip_IR -> geoip)
        remote_file="${dat%%_*}"
        local dest="${xui_folder}/bin/${dat}.dat"
        local temp_file="${dest}.tmp.$$"
        rm -f "$temp_file"
        # -z (against the live file, not the temp file) skips the download
        # (server answers 304) when the local copy is already current.
        http_code=$(curl -sSfLRo "$temp_file" -z "$dest" -w '%{http_code}' \
            https://github.com/${dat_source}/releases/latest/download/${remote_file}.dat)
        if [[ $? -ne 0 ]]; then
            echo -e "$(tf "${red}%s.dat: download failed${plain}" "${dat}")"
            rm -f "$temp_file"
            failed=1
        elif [[ "$http_code" == "304" ]]; then
            echo -e "$(tf "%s.dat: already up to date" "${dat}")"
            rm -f "$temp_file"
        elif [[ ! -s "$temp_file" ]]; then
            echo -e "$(tf "${red}%s.dat: downloaded file is empty${plain}" "${dat}")"
            rm -f "$temp_file"
            failed=1
        else
            mv -f "$temp_file" "$dest"
            if [[ $? -ne 0 ]]; then
                echo -e "$(tf "${red}%s.dat: failed to install${plain}" "${dat}")"
                rm -f "$temp_file"
                failed=1
            else
                echo -e "$(tf "${green}%s.dat: updated${plain}" "${dat}")"
                geo_updated=1
            fi
        fi
    done
    return $failed
}

run_geo_update() {
    local name="$1"
    shift
    geo_updated=0
    "$@"
    if [[ $? -ne 0 ]]; then
        echo -e "$(tf "${red}Some %s could not be updated. Check the errors above.${plain}" "${name}")"
    elif [[ $geo_updated -eq 1 ]]; then
        echo -e "$(tf "${green}%s have been updated successfully!${plain}" "${name}")"
        restart
    else
        echo -e "$(tf "${green}%s are already up to date, restart is not needed.${plain}" "${name}")"
    fi
}

update_geo() {
    echo -e "$(t "${green}\\t1.${plain} Loyalsoldier (geoip.dat, geosite.dat)")"
    echo -e "$(t "${green}\\t2.${plain} FDeghy (geoip_IR.dat, geosite_IR.dat)")"
    echo -e "$(t "${green}\\t3.${plain} runetfreedom (geoip_RU.dat, geosite_RU.dat)")"
    echo -e "$(t "${green}\\t4.${plain} All")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
    read -rp "$(t "Choose an option: ")" choice

    case "$choice" in
        0)
            show_menu
            ;;
        1)
            run_geo_update "$(t "Loyalsoldier datasets")" update_geofiles "main"
            ;;
        2)
            run_geo_update "$(t "FDeghy datasets")" update_geofiles "IR"
            ;;
        3)
            run_geo_update "$(t "runetfreedom datasets")" update_geofiles "RU"
            ;;
        4)
            run_geo_update "$(t "geo files")" update_all_geofiles
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            update_geo
            ;;
    esac

    before_show_menu
}

install_acme() {
    # Check if acme.sh is already installed
    if command -v ~/.acme.sh/acme.sh &> /dev/null; then
        LOGI "$(t "acme.sh is already installed.")"
        return 0
    fi

    LOGI "$(t "Installing acme.sh...")"
    cd ~ || return 1 # Ensure you can change to the home directory

    if ! command -v curl > /dev/null 2>&1; then
        LOGE "$(t "Installation of acme.sh failed.")"
        return 1
    fi
    (set -o pipefail; curl -s https://get.acme.sh | sh)
    if [ $? -ne 0 ]; then
        LOGE "$(t "Installation of acme.sh failed.")"
        return 1
    else
        LOGI "$(t "Installation of acme.sh succeeded.")"
    fi

    return 0
}

ssl_cert_issue_main() {
    echo -e "$(t "${green}\\t1.${plain} Get SSL (Domain)")"
    echo -e "$(t "${green}\\t2.${plain} Revoke & Remove")"
    echo -e "$(t "${green}\\t3.${plain} Force Renew")"
    echo -e "$(t "${green}\\t4.${plain} Show Existing Domains")"
    echo -e "$(t "${green}\\t5.${plain} Set Cert paths for the panel")"
    echo -e "$(t "${green}\\t6.${plain} Get SSL for IP Address (6-day cert, auto-renews)")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"

    read -rp "$(t "Choose an option: ")" choice
    case "$choice" in
        0)
            show_menu
            ;;
        1)
            ssl_cert_issue
            ssl_cert_issue_main
            ;;
        2)
            local domains=$(find /root/cert/ -mindepth 1 -maxdepth 1 -type d -exec basename {} \; 2> /dev/null)
            if [ -z "$domains" ]; then
                echo "$(t "No certificates found to revoke.")"
            else
                echo "$(t "Existing domains:")"
                echo "$domains"
                read -rp "$(t "Please enter a domain from the list to revoke and remove the certificate: ")" domain
                if [[ -n "$domain" ]] && printf '%s\n' "$domains" | grep -Fxq -- "$domain"; then
                    # The IP-cert flow (option 6) stores files under /root/cert/ip, but acme.sh
                    # tracks the cert under the actual IP address(es). Resolve those so renewal
                    # state is torn down too; otherwise the acme.sh cron re-creates the deleted cert.
                    local acme_ids="${domain}"
                    if [[ "${domain}" == "ip" && -f /root/cert/ip/.xui-ip-ssl/current/config ]]; then
                        if ! ip_ssl_revoke_managed /root/cert/ip; then
                            LOGE "$(t "Could not remove the managed IP certificate.")"
                            return 1
                        fi
                        acme_ids=''
                    elif [[ "${domain}" == "ip" ]]; then
                        acme_ids=$(~/.acme.sh/acme.sh --list 2> /dev/null | awk 'NR>1 {print $1}' | grep -E '^([0-9]{1,3}\.){3}[0-9]{1,3}$|:')
                    fi
                    for id in ${acme_ids}; do
                        [[ -n "${id}" ]] || continue
                        # Best-effort revoke at the CA, then drop acme.sh renewal tracking.
                        ~/.acme.sh/acme.sh --revoke -d "${id}" > /dev/null 2>&1
                        ~/.acme.sh/acme.sh --remove -d "${id}" > /dev/null 2>&1
                        # --remove leaves the cert files on disk, so delete the state dirs (RSA + ECC).
                        rm -rf -- ~/.acme.sh/"${id}" ~/.acme.sh/"${id}_ecc"
                    done
                    # Delete the local certificate files for this domain.
                    if [[ "${domain}" != "ip" || ! -d /root/cert/ip/.xui-ip-ssl ]]; then
                        rm -rf -- "/root/cert/${domain}"
                    fi
                    LOGI "$(tf "Certificate revoked and removed for domain: %s" "${domain}")"

                    # If the panel currently serves this domain's cert, clear the stored paths
                    # so it stops loading the now-deleted files, then restart.
                    local existing_cert=$(${xui_folder}/x-ui setting -getCert 2> /dev/null | grep 'cert:' | awk -F': ' '{print $2}' | tr -d '[:space:]')
                    if [[ "${existing_cert}" == "/root/cert/${domain}/"* ]]; then
                        ${xui_folder}/x-ui cert -reset 2>&1 | translate_setting_output
                        LOGI "$(tf "Cleared panel certificate paths referencing %s; restarting panel." "${domain}")"
                        restart
                    fi
                else
                    echo "$(t "Invalid domain entered.")"
                fi
            fi
            ssl_cert_issue_main
            ;;
        3)
            local domains=$(find /root/cert/ -mindepth 1 -maxdepth 1 -type d -exec basename {} \; 2> /dev/null)
            if [ -z "$domains" ]; then
                echo "$(t "No certificates found to renew.")"
            else
                echo "$(t "Existing domains:")"
                echo "$domains"
                read -rp "$(t "Please enter a domain from the list to renew the SSL certificate: ")" domain
                if [[ -n "$domain" ]] && printf '%s\n' "$domains" | grep -Fxq -- "$domain"; then
                    if [[ "$domain" == ip && -f /root/cert/ip/.xui-ip-ssl/current/config ]]; then
                        if ip_ssl_scheduled /root/cert/ip renew-force; then
                            LOGI "$(t "IP certificate renewed.")"
                        else
                            LOGE "$(t "IP certificate renewal failed.")"
                        fi
                    elif [[ ! -x ~/.acme.sh/acme.sh ]]; then
                        LOGE "$(t "acme.sh is not installed, so the certificate cannot be renewed.")"
                    elif ~/.acme.sh/acme.sh --renew -d "${domain}" --force; then
                        LOGI "$(tf "Certificate forcefully renewed for domain: %s" "$domain")"
                    else
                        LOGE "$(tf "Certificate renewal failed for domain: %s" "$domain")"
                    fi
                else
                    echo "$(t "Invalid domain entered.")"
                fi
            fi
            ssl_cert_issue_main
            ;;
        4)
            local domains=$(find /root/cert/ -mindepth 1 -maxdepth 1 -type d -exec basename {} \; 2> /dev/null)
            if [ -z "$domains" ]; then
                echo "$(t "No certificates found under /root/cert.")"
            else
                echo "$(t "Existing domains and their paths:")"
                for domain in $domains; do
                    local cert_path="/root/cert/${domain}/fullchain.pem"
                    local key_path="/root/cert/${domain}/privkey.pem"
                    if [[ -f "${cert_path}" && -f "${key_path}" ]]; then
                        echo -e "$(tf "Domain: %s" "${domain}")"
                        echo -e "$(tf "\\tCertificate Path: %s" "${cert_path}")"
                        echo -e "$(tf "\\tPrivate Key Path: %s" "${key_path}")"
                    else
                        echo -e "$(tf "Domain: %s - Certificate or Key missing." "${domain}")"
                    fi
                done
            fi
            # The panel's configured certificate may live outside /root/cert
            # (e.g. certbot under /etc/letsencrypt) — show it too (#5070).
            local panel_cert=$(${xui_folder}/x-ui setting -getCert 2> /dev/null | grep 'cert:' | awk -F': ' '{print $2}' | tr -d '[:space:]')
            if [[ -n "${panel_cert}" && "${panel_cert}" != /root/cert/* ]]; then
                echo -e "$(tf "Panel certificate (custom path): %s" "${panel_cert}")"
                if [[ -f "${panel_cert}" ]] && command -v openssl > /dev/null 2>&1; then
                    local panel_sans=$(openssl x509 -in "${panel_cert}" -noout -ext subjectAltName 2> /dev/null \
                        | grep -Eo 'DNS:[^,[:space:]]+' | cut -d: -f2 | tr '\n' ' ')
                    [[ -n "${panel_sans}" ]] && echo -e "$(tf "\\tCovers: %s" "${panel_sans}")"
                fi
            fi
            ssl_cert_issue_main
            ;;
        5)
            echo -e "$(t "${green}\\t1.${plain} Use a certificate from /root/cert")"
            echo -e "$(t "${green}\\t2.${plain} Enter custom certificate file paths (e.g. certbot, /etc/letsencrypt/...)")"
            read -rp "$(t "Choose an option: ")" pathChoice
            if [[ "$pathChoice" == "2" ]]; then
                read -rp "$(t "Certificate file path (fullchain): ")" webCertFile
                read -rp "$(t "Private key file path: ")" webKeyFile
                if [[ -f "${webCertFile}" && -f "${webKeyFile}" ]]; then
                    ${xui_folder}/x-ui cert -webCert "$webCertFile" -webCertKey "$webKeyFile" 2>&1 | translate_setting_output
                    echo "$(t "Panel certificate paths set:")"
                    echo "$(tf "  - Certificate File: %s" "$webCertFile")"
                    echo "$(tf "  - Private Key File: %s" "$webKeyFile")"
                    restart
                else
                    echo "$(t "Certificate or private key file not found.")"
                fi
                ssl_cert_issue_main
                return
            fi
            local domains=$(find /root/cert/ -mindepth 1 -maxdepth 1 -type d -exec basename {} \; 2> /dev/null)
            if [ -z "$domains" ]; then
                echo "$(t "No certificates found.")"
            else
                echo "$(t "Available domains:")"
                echo "$domains"
                read -rp "$(t "Please choose a domain to set the panel paths: ")" domain

                if [[ -n "$domain" ]] && printf '%s\n' "$domains" | grep -Fxq -- "$domain"; then
                    local webCertFile="/root/cert/${domain}/fullchain.pem"
                    local webKeyFile="/root/cert/${domain}/privkey.pem"

                    if [[ -f "${webCertFile}" && -f "${webKeyFile}" ]]; then
                        ${xui_folder}/x-ui cert -webCert "$webCertFile" -webCertKey "$webKeyFile" 2>&1 | translate_setting_output
                        echo "$(tf "Panel paths set for domain: %s" "$domain")"
                        echo "$(tf "  - Certificate File: %s" "$webCertFile")"
                        echo "$(tf "  - Private Key File: %s" "$webKeyFile")"
                        # Register the acme.sh install-cert hook so auto-renewal copies the
                        # renewed cert to these paths and reloads the panel. Without it acme.sh
                        # renews but never updates /root/cert, silently serving a stale cert.
                        if command -v ~/.acme.sh/acme.sh &> /dev/null && ~/.acme.sh/acme.sh --list 2> /dev/null | awk '{print $1}' | grep -Fxq "${domain}"; then
                            ~/.acme.sh/acme.sh --installcert --force -d "${domain}" \
                                --key-file "${webKeyFile}" \
                                --fullchain-file "${webCertFile}" \
                                --reloadcmd "x-ui restart" > /dev/null 2>&1 || true
                            echo "$(tf "Registered acme.sh auto-renewal hook for %s." "${domain}")"
                        fi
                        restart
                    else
                        echo "$(tf "Certificate or private key not found for domain: %s." "$domain")"
                    fi
                else
                    echo "$(t "Invalid domain entered.")"
                fi
            fi
            ssl_cert_issue_main
            ;;
        6)
            echo -e "$(t "${yellow}Let's Encrypt SSL Certificate for IP Address${plain}")"
            echo -e "$(t "This will obtain a certificate for your server's IP using the shortlived profile.")"
            echo -e "$(t "${yellow}Certificate valid for ~6 days, auto-renews via acme.sh cron job.${plain}")"
            echo -e "$(t "${yellow}Port 80 must be open and accessible from the internet.${plain}")"
            confirm "$(t "Do you want to proceed?")" "y"
            if [[ $? == 0 ]]; then
                ssl_cert_issue_for_ip
            fi
            ssl_cert_issue_main
            ;;

        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            ssl_cert_issue_main
            ;;
    esac
}

ssl_cert_issue_for_ip() {
    local certPath="${1:-/root/cert/ip}"
    LOGI "$(t "Starting automatic SSL certificate generation for server IP...")"
    LOGI "$(t "Using Let's Encrypt shortlived profile (~6 days validity, auto-renews)")"

    local existing_webBasePath=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'webBasePath: .+' | awk '{print $2}')
    local existing_port=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'port: .+' | awk '{print $2}')

    # Get server IP
    local URL_lists=(
        "https://api4.ipify.org"
        "https://ipv4.icanhazip.com"
        "https://v4.api.ipinfo.io/ip"
        "https://ipv4.myexternalip.com/raw"
        "https://4.ident.me"
        "https://check-host.net/ip"
    )
    local server_ip=""
    for ip_address in "${URL_lists[@]}"; do
        local response=$(curl -s -w "\n%{http_code}" --max-time 3 "${ip_address}" 2> /dev/null)
        local http_code=$(echo "$response" | tail -n1)
        local ip_result=$(echo "$response" | sed '$d' | tr -d '[:space:]"')
        if [[ "${http_code}" == "200" ]] && ip_ssl_ipv4 "$ip_result"; then
            server_ip="${ip_result}"
            break
        fi
    done

    if [[ -n "$server_ip" ]]; then
        LOGI "$(tf "Server IP detected: %s" "${server_ip}")"
        if ! confirm "$(tf "Is %s the correct incoming public IPv4 address for this server?" "${server_ip}")" "y"; then
            server_ip=""
        fi
    else
        LOGI "$(t "Could not auto-detect server IP from any provider.")"
    fi

    if [[ -z "$server_ip" ]]; then
        prompt_server_ipv4 || return 1
    fi

    LOGI "$(tf "Issuing certificate for server IP: %s" "${server_ip}")"

    local ipv6_addr
    ipv6_addr=$(ip_ssl_select_ipv6 1) || return 1

    # check for acme.sh first
    if ! command -v ~/.acme.sh/acme.sh &> /dev/null; then
        LOGI "$(t "acme.sh not found, installing...")"
        install_acme
        if [ $? -ne 0 ]; then
            LOGE "$(t "Failed to install acme.sh")"
            return 1
        fi
    fi

    # install socat
    case "${release}" in
        ubuntu | debian | armbian)
            apt-get update > /dev/null 2>&1 && apt-get install socat -y > /dev/null 2>&1
            ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol)
            dnf makecache -y > /dev/null 2>&1 && dnf -y install socat > /dev/null 2>&1
            ;;
        centos)
            if [[ "${VERSION_ID}" =~ ^7 ]]; then
                yum makecache -y > /dev/null 2>&1 && yum -y install socat > /dev/null 2>&1
            else
                dnf makecache -y > /dev/null 2>&1 && dnf -y install socat > /dev/null 2>&1
            fi
            ;;
        arch | manjaro | parch)
            pacman -Sy --noconfirm socat > /dev/null 2>&1
            ;;
        opensuse-tumbleweed | opensuse-leap)
            zypper refresh > /dev/null 2>&1 && zypper -q install -y socat > /dev/null 2>&1
            ;;
        alpine)
            apk add socat curl openssl flock dcron > /dev/null 2>&1
            ;;
        *)
            LOGW "$(t "Unsupported OS for automatic socat installation")"
            ;;
    esac

    # Choose port for HTTP-01 listener (default 80, allow override)
    local WebPort=""
    read -rp "$(t "Port to use for ACME HTTP-01 listener (default 80): ")" WebPort
    WebPort="${WebPort:-80}"
    if ! [[ "${WebPort}" =~ ^[0-9]+$ ]] || ((10#${WebPort} < 1 || 10#${WebPort} > 65535)); then
        LOGE "$(t "Invalid port provided. Falling back to 80.")"
        WebPort=80
    fi

    while true; do
        if is_port_in_use "${WebPort}"; then
            LOGI "$(tf "Port %s is currently in use." "${WebPort}")"

            local alt_port=""
            read -rp "$(t "Enter another port for acme.sh standalone listener (leave empty to abort): ")" alt_port
            alt_port="${alt_port// /}"
            if [[ -z "${alt_port}" ]]; then
                LOGE "$(tf "Port %s is busy; cannot proceed with issuance." "${WebPort}")"
                return 1
            fi
            if ! [[ "${alt_port}" =~ ^[0-9]+$ ]] || ((10#${alt_port} < 1 || 10#${alt_port} > 65535)); then
                LOGE "$(t "Invalid port provided.")"
                return 1
            fi
            WebPort="${alt_port}"
            continue
        else
            LOGI "$(tf "Port %s is free and ready for standalone validation." "${WebPort}")"
            break
        fi
    done

    LOGI "$(tf "Using port %s to issue certificate for IP: %s" "${WebPort}" "${server_ip}")"
    if [[ "${WebPort}" -ne 80 ]]; then
        LOGI "$(tf "Reminder: Let's Encrypt still reaches port 80; forward external port 80 to %s for validation." "${WebPort}")"
    fi

    # Reload command - restarts panel after renewal
    local reloadCmd="systemctl restart x-ui 2>/dev/null || rc-service x-ui restart 2>/dev/null"

    ip_ssl_enable_openrc_cron "$release" || return 1
    if ! ip_ssl_issue_and_install "$HOME/.acme.sh/acme.sh" "$server_ip" "$ipv6_addr" "$WebPort" "$certPath" "$reloadCmd"; then
        return 1
    fi
    LOGI "$(t "Certificate files installed and verified successfully")"
    ~/.acme.sh/acme.sh --upgrade --auto-upgrade > /dev/null 2>&1

    # Prompt user to set panel paths after successful certificate installation
    local webCertFile="${certPath}/fullchain.pem"
    local webKeyFile="${certPath}/privkey.pem"

    read -rp "$(t "Would you like to set this certificate for the panel? (y/n): ")" setPanel
    if [[ "$setPanel" == "y" || "$setPanel" == "Y" ]]; then
        if [[ -f "$webCertFile" && -f "$webKeyFile" ]]; then
            ${xui_folder}/x-ui cert -webCert "$webCertFile" -webCertKey "$webKeyFile" 2>&1 | translate_setting_output
            LOGI "$(tf "Panel paths set for IP: %s" "$server_ip")"
            LOGI "$(tf "  - Certificate File: %s" "$webCertFile")"
            LOGI "$(tf "  - Private Key File: %s" "$webKeyFile")"
            LOGI "$(t "  - Validity: ~6 days (auto-renews via the x-ui IP certificate job)")"
            echo -e "$(tf "${green}Access URL: https://%s:%s%s${plain}" "${server_ip}" "${existing_port}" "${existing_webBasePath}")"
            if [[ -n "$ipv6_addr" ]]; then
                echo -e "$(tf "${green}IPv6 access URL: https://[%s]:%s%s${plain}" "${ipv6_addr}" "${existing_port}" "${existing_webBasePath}")"
            fi
            LOGI "$(t "Panel will restart to apply SSL certificate...")"
            restart
        else
            LOGE "$(tf "Error: Certificate or private key file not found for IP: %s." "$server_ip")"
            return 1
        fi
    else
        LOGI "$(t "Skipping panel path setting.")"
    fi

    return 0
}

ssl_cert_issue() {
    local existing_webBasePath=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'webBasePath: .+' | awk '{print $2}')
    local existing_port=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'port: .+' | awk '{print $2}')
    # check for acme.sh first
    if ! command -v ~/.acme.sh/acme.sh &> /dev/null; then
        echo "$(t "acme.sh could not be found. we will install it")"
        install_acme
        if [ $? -ne 0 ]; then
            LOGE "$(t "install acme failed, please check logs")"
            exit 1
        fi
    fi

    # install socat
    case "${release}" in
        ubuntu | debian | armbian)
            apt-get update > /dev/null 2>&1 && apt-get install socat -y > /dev/null 2>&1
            ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol)
            dnf makecache -y > /dev/null 2>&1 && dnf -y install socat > /dev/null 2>&1
            ;;
        centos)
            if [[ "${VERSION_ID}" =~ ^7 ]]; then
                yum makecache -y > /dev/null 2>&1 && yum -y install socat > /dev/null 2>&1
            else
                dnf makecache -y > /dev/null 2>&1 && dnf -y install socat > /dev/null 2>&1
            fi
            ;;
        arch | manjaro | parch)
            pacman -Sy --noconfirm socat > /dev/null 2>&1
            ;;
        opensuse-tumbleweed | opensuse-leap)
            zypper refresh > /dev/null 2>&1 && zypper -q install -y socat > /dev/null 2>&1
            ;;
        alpine)
            apk add socat curl openssl > /dev/null 2>&1
            ;;
        *)
            LOGW "$(t "Unsupported OS for automatic socat installation")"
            ;;
    esac
    if [ $? -ne 0 ]; then
        LOGE "$(t "install socat failed, please check logs")"
        exit 1
    else
        LOGI "$(t "install socat succeed...")"
    fi

    # get the domain here, and we need to verify it
    local domain=""
    while true; do
        read -rp "$(t "Please enter your domain name: ")" domain
        domain="${domain// /}" # Trim whitespace

        if [[ -z "$domain" ]]; then
            LOGE "$(t "Domain name cannot be empty. Please try again.")"
            continue
        fi

        if ! is_domain "$domain"; then
            LOGE "$(tf "Invalid domain format: %s. Please enter a valid domain name." "${domain}")"
            continue
        fi

        break
    done
    LOGD "$(tf "Your domain is: %s, checking it..." "${domain}")"
    SSL_ISSUED_DOMAIN="${domain}"

    # detect existing certificate and reuse it only if its files are actually
    # present and non-empty. acme.sh stores ECC certs under ${domain}_ecc and RSA
    # certs under ${domain}; a failed issuance can leave a domain entry in --list
    # with no usable cert files, which must not be reused (it produces a 0-byte
    # fullchain.pem). Broken partial state is cleaned up so issuance can proceed.
    local cert_exists=0
    if ~/.acme.sh/acme.sh --list 2> /dev/null | awk '{print $1}' | grep -Fxq "${domain}"; then
        local acmeCertDir=""
        if [[ -s ~/.acme.sh/${domain}_ecc/fullchain.cer && -s ~/.acme.sh/${domain}_ecc/${domain}.key ]]; then
            acmeCertDir=~/.acme.sh/${domain}_ecc
        elif [[ -s ~/.acme.sh/${domain}/fullchain.cer && -s ~/.acme.sh/${domain}/${domain}.key ]]; then
            acmeCertDir=~/.acme.sh/${domain}
        fi
        if [[ -n "${acmeCertDir}" ]]; then
            cert_exists=1
            local certInfo=$(~/.acme.sh/acme.sh --list 2> /dev/null | grep -F "${domain}")
            LOGI "$(tf "Existing certificate found for %s, will reuse it." "${domain}")"
            [[ -n "${certInfo}" ]] && LOGI "${certInfo}"
        else
            LOGW "$(tf "Found incomplete acme.sh state for %s (no valid certificate files); cleaning it up and re-issuing." "${domain}")"
            rm -rf ~/.acme.sh/${domain} ~/.acme.sh/${domain}_ecc
        fi
    fi
    if [[ ${cert_exists} -eq 0 ]]; then
        LOGI "$(t "Your domain is ready for issuing certificates now...")"
    fi

    # create a directory for the certificate
    certPath="/root/cert/${domain}"
    if [ ! -d "$certPath" ]; then
        mkdir -p "$certPath"
    else
        rm -rf "$certPath"
        mkdir -p "$certPath"
    fi

    # get the port number for the standalone server
    local WebPort=80
    read -rp "$(t "Please choose which port to use (default is 80): ")" WebPort
    if [[ -z ${WebPort} ]]; then
        WebPort=80
    elif [[ ! ${WebPort} =~ ^[1-9][0-9]*$ || ${WebPort} -gt 65535 ]]; then
        LOGE "$(tf "Your input %s is invalid, will use default port 80." "${WebPort}")"
        WebPort=80
    fi
    LOGI "$(tf "Will use port: %s to issue certificates. Please make sure this port is open." "${WebPort}")"

    if [[ ${cert_exists} -eq 0 ]]; then
        # issue the certificate
        ~/.acme.sh/acme.sh --set-default-ca --server letsencrypt --force
        ~/.acme.sh/acme.sh --issue -d ${domain} $(acme_listen_flag) --standalone --httpport ${WebPort} --force
        if [ $? -ne 0 ]; then
            LOGE "$(t "Issuing certificate failed, please check logs.")"
            rm -rf ~/.acme.sh/${domain} ~/.acme.sh/${domain}_ecc
            exit 1
        else
            LOGE "$(t "Issuing certificate succeeded, installing certificates...")"
        fi
    else
        LOGI "$(t "Using existing certificate, installing certificates...")"
    fi

    reloadCmd="x-ui restart"

    LOGI "$(t "Default --reloadcmd for ACME is: ${yellow}x-ui restart")"
    LOGI "$(t "This command will run on every certificate issue and renew.")"
    read -rp "$(t "Would you like to modify --reloadcmd for ACME? (y/n): ")" setReloadcmd
    if [[ "$setReloadcmd" == "y" || "$setReloadcmd" == "Y" ]]; then
        echo -e "$(t "\\n${green}\\t1.${plain} Preset: systemctl reload nginx ; x-ui restart")"
        echo -e "$(t "${green}\\t2.${plain} Input your own command")"
        echo -e "$(t "${green}\\t0.${plain} Keep default reloadcmd")"
        read -rp "$(t "Choose an option: ")" choice
        case "$choice" in
            1)
                LOGI "$(t "Reloadcmd is: systemctl reload nginx ; x-ui restart")"
                reloadCmd="systemctl reload nginx ; x-ui restart"
                ;;
            2)
                LOGD "$(t "It's recommended to put x-ui restart at the end, so it won't raise an error if other services fails")"
                read -rp "$(t "Please enter your reloadcmd (example: systemctl reload nginx ; x-ui restart): ")" reloadCmd
                LOGI "$(tf "Your reloadcmd is: %s" "${reloadCmd}")"
                ;;
            *)
                LOGI "$(t "Keep default reloadcmd")"
                ;;
        esac
    fi

    # install the certificate
    local installOutput=""
    installOutput=$(~/.acme.sh/acme.sh --installcert --force -d ${domain} \
        --key-file /root/cert/${domain}/privkey.pem \
        --fullchain-file /root/cert/${domain}/fullchain.pem --reloadcmd "${reloadCmd}" 2>&1)
    local installRc=$?
    if [[ ${installRc} -ne 0 ]]; then
        echo "${installOutput}"
    fi

    local installWroteFiles=0
    if echo "${installOutput}" | grep -q "Installing key to:" && echo "${installOutput}" | grep -q "Installing full chain to:"; then
        installWroteFiles=1
    fi

    if [[ -f "/root/cert/${domain}/privkey.pem" && -f "/root/cert/${domain}/fullchain.pem" && (${installRc} -eq 0 || ${installWroteFiles} -eq 1) ]]; then
        LOGI "$(t "Installing certificate succeeded, enabling auto renew...")"
    else
        LOGE "$(t "Installing certificate failed, exiting.")"
        if [[ ${cert_exists} -eq 0 ]]; then
            rm -rf ~/.acme.sh/${domain} ~/.acme.sh/${domain}_ecc
        fi
        exit 1
    fi

    # enable auto-renew
    ~/.acme.sh/acme.sh --upgrade --auto-upgrade > /dev/null 2>&1
    if [ $? -ne 0 ]; then
        LOGE "$(t "Auto renew failed, certificate details:")"
        ls -lah "$certPath"/* 2> /dev/null
        chmod 600 $certPath/privkey.pem
        chmod 644 $certPath/fullchain.pem
        exit 1
    else
        LOGI "$(t "Auto renew succeeded, certificate details:")"
        ls -lah "$certPath"/* 2> /dev/null
        chmod 600 $certPath/privkey.pem
        chmod 644 $certPath/fullchain.pem
    fi

    # Prompt user to set panel paths after successful certificate installation
    read -rp "$(t "Would you like to set this certificate for the panel? (y/n): ")" setPanel
    if [[ "$setPanel" == "y" || "$setPanel" == "Y" ]]; then
        local webCertFile="/root/cert/${domain}/fullchain.pem"
        local webKeyFile="/root/cert/${domain}/privkey.pem"

        if [[ -f "$webCertFile" && -f "$webKeyFile" ]]; then
            ${xui_folder}/x-ui cert -webCert "$webCertFile" -webCertKey "$webKeyFile" 2>&1 | translate_setting_output
            LOGI "$(tf "Panel paths set for domain: %s" "$domain")"
            LOGI "$(tf "  - Certificate File: %s" "$webCertFile")"
            LOGI "$(tf "  - Private Key File: %s" "$webKeyFile")"
            echo -e "$(tf "${green}Access URL: https://%s:%s%s${plain}" "${domain}" "${existing_port}" "${existing_webBasePath}")"
            restart
        else
            LOGE "$(tf "Error: Certificate or private key file not found for domain: %s." "$domain")"
        fi
    else
        LOGI "$(t "Skipping panel path setting.")"
    fi
}

ssl_cert_issue_CF() {
    local existing_webBasePath=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'webBasePath: .+' | awk '{print $2}')
    local existing_port=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'port: .+' | awk '{print $2}')
    LOGI "$(t "****** Instructions for Use ******")"
    LOGI "$(t "Follow the steps below to complete the process:")"
    LOGI "$(t "1. A Cloudflare API Token (recommended, scoped to Zone:DNS:Edit) or the Global API Key + registered email.")"
    LOGI "$(t "2. The Domain Name.")"
    LOGI "$(t "3. Once the certificate is issued, you will be prompted to set the certificate for the panel (optional).")"
    LOGI "$(t "4. The script also supports automatic renewal of the SSL certificate after installation.")"

    confirm "$(t "Do you confirm the information and wish to proceed? [y/n]")" "y"

    if [ $? -eq 0 ]; then
        # Check for acme.sh first
        if ! command -v ~/.acme.sh/acme.sh &> /dev/null; then
            echo "$(t "acme.sh could not be found. We will install it.")"
            install_acme
            if [ $? -ne 0 ]; then
                LOGE "$(t "Install acme failed, please check logs.")"
                exit 1
            fi
        fi

        CF_Domain=""

        LOGD "$(t "Please set a domain name:")"
        read -rp "$(t "Input your domain here: ")" CF_Domain
        LOGD "$(tf "Your domain name is set to: %s" "${CF_Domain}")"

        # Cloudflare API credentials: an API Token (recommended, scoped to a
        # single zone) or the account-wide Global API Key. acme.sh reads
        # CF_Token for tokens, or CF_Key + CF_Email for the Global Key.
        CF_KeyType=""
        read -rp "$(t "Are you using a Cloudflare API Token or Global API Key? (t/g) [Default t]: ")" CF_KeyType
        CF_KeyType=${CF_KeyType:-t}

        if [[ "$CF_KeyType" == "g" || "$CF_KeyType" == "G" ]]; then
            CF_GlobalKey=""
            CF_AccountEmail=""
            LOGD "$(t "Please set the Global API Key:")"
            read -rp "$(t "Input your key here: ")" CF_GlobalKey
            LOGD "$(t "Please set up the registered email:")"
            read -rp "$(t "Input your email here: ")" CF_AccountEmail
            export CF_Key="${CF_GlobalKey}"
            export CF_Email="${CF_AccountEmail}"
        else
            CF_ApiToken=""
            LOGD "$(t "Please set the API Token:")"
            read -rp "$(t "Input your token here: ")" CF_ApiToken
            export CF_Token="${CF_ApiToken}"
        fi

        if [[ -z "${CF_Domain}" ]] || { [[ -z "${CF_ApiToken:-}" ]] && [[ -z "${CF_GlobalKey:-}" ]]; }; then
            LOGE "$(t "Domain name and Cloudflare credentials cannot be empty.")"
            exit 1
        fi
        if ! is_domain "${CF_Domain}"; then
            LOGE "$(t "Invalid domain format. Please enter a valid domain name.")"
            exit 1
        fi

        # Set the default CA to Let's Encrypt
        ~/.acme.sh/acme.sh --set-default-ca --server letsencrypt --force
        if [ $? -ne 0 ]; then
            LOGE "$(t "Default CA, Let'sEncrypt fail, script exiting...")"
            exit 1
        fi

        # Issue the certificate using Cloudflare DNS
        ~/.acme.sh/acme.sh --issue --dns dns_cf -d ${CF_Domain} -d *.${CF_Domain} --log --force
        if [ $? -ne 0 ]; then
            LOGE "$(t "Certificate issuance failed, script exiting...")"
            exit 1
        else
            LOGI "$(t "Certificate issued successfully, Installing...")"
        fi

        # Install the certificate
        certPath="/root/cert/${CF_Domain}"
        if [ -d "$certPath" ]; then
            rm -rf ${certPath}
        fi

        mkdir -p ${certPath}
        if [ $? -ne 0 ]; then
            LOGE "$(tf "Failed to create directory: %s" "${certPath}")"
            exit 1
        fi

        reloadCmd="x-ui restart"

        LOGI "$(t "Default --reloadcmd for ACME is: ${yellow}x-ui restart")"
        LOGI "$(t "This command will run on every certificate issue and renew.")"
        read -rp "$(t "Would you like to modify --reloadcmd for ACME? (y/n): ")" setReloadcmd
        if [[ "$setReloadcmd" == "y" || "$setReloadcmd" == "Y" ]]; then
            echo -e "$(t "\\n${green}\\t1.${plain} Preset: systemctl reload nginx ; x-ui restart")"
            echo -e "$(t "${green}\\t2.${plain} Input your own command")"
            echo -e "$(t "${green}\\t0.${plain} Keep default reloadcmd")"
            read -rp "$(t "Choose an option: ")" choice
            case "$choice" in
                1)
                    LOGI "$(t "Reloadcmd is: systemctl reload nginx ; x-ui restart")"
                    reloadCmd="systemctl reload nginx ; x-ui restart"
                    ;;
                2)
                    LOGD "$(t "It's recommended to put x-ui restart at the end, so it won't raise an error if other services fails")"
                    read -rp "$(t "Please enter your reloadcmd (example: systemctl reload nginx ; x-ui restart): ")" reloadCmd
                    LOGI "$(tf "Your reloadcmd is: %s" "${reloadCmd}")"
                    ;;
                *)
                    LOGI "$(t "Keep default reloadcmd")"
                    ;;
            esac
        fi
        ~/.acme.sh/acme.sh --installcert --force -d ${CF_Domain} -d *.${CF_Domain} \
            --key-file ${certPath}/privkey.pem \
            --fullchain-file ${certPath}/fullchain.pem --reloadcmd "${reloadCmd}"

        if [ $? -ne 0 ]; then
            LOGE "$(t "Certificate installation failed, script exiting...")"
            exit 1
        else
            LOGI "$(t "Certificate installed successfully, Turning on automatic updates...")"
        fi

        # Enable auto-update
        ~/.acme.sh/acme.sh --upgrade --auto-upgrade > /dev/null 2>&1
        if [ $? -ne 0 ]; then
            LOGE "$(t "Auto update setup failed, script exiting...")"
            exit 1
        else
            LOGI "$(t "The certificate is installed and auto-renewal is turned on. Specific information is as follows:")"
            ls -lah ${certPath}/* 2> /dev/null
            chmod 600 ${certPath}/privkey.pem
            chmod 644 ${certPath}/fullchain.pem
        fi

        # Prompt user to set panel paths after successful certificate installation
        read -rp "$(t "Would you like to set this certificate for the panel? (y/n): ")" setPanel
        if [[ "$setPanel" == "y" || "$setPanel" == "Y" ]]; then
            local webCertFile="${certPath}/fullchain.pem"
            local webKeyFile="${certPath}/privkey.pem"

            if [[ -f "$webCertFile" && -f "$webKeyFile" ]]; then
                ${xui_folder}/x-ui cert -webCert "$webCertFile" -webCertKey "$webKeyFile" 2>&1 | translate_setting_output
                LOGI "$(tf "Panel paths set for domain: %s" "$CF_Domain")"
                LOGI "$(tf "  - Certificate File: %s" "$webCertFile")"
                LOGI "$(tf "  - Private Key File: %s" "$webKeyFile")"
                echo -e "$(tf "${green}Access URL: https://%s:%s%s${plain}" "${CF_Domain}" "${existing_port}" "${existing_webBasePath}")"
                restart
            else
                LOGE "$(tf "Error: Certificate or private key file not found for domain: %s." "$CF_Domain")"
            fi
        else
            LOGI "$(t "Skipping panel path setting.")"
        fi
    else
        show_menu
    fi
}

run_speedtest() {
    # Check if Speedtest is already installed
    if ! command -v speedtest &> /dev/null; then
        # If not installed, determine installation method
        if command -v snap &> /dev/null; then
            # Use snap to install Speedtest
            echo "$(t "Installing Speedtest using snap...")"
            snap install speedtest
        else
            # Fallback to using package managers
            local pkg_manager=""
            local speedtest_install_script=""

            if command -v dnf &> /dev/null; then
                pkg_manager="dnf"
                speedtest_install_script="https://packagecloud.io/install/repositories/ookla/speedtest-cli/script.rpm.sh"
            elif command -v yum &> /dev/null; then
                pkg_manager="yum"
                speedtest_install_script="https://packagecloud.io/install/repositories/ookla/speedtest-cli/script.rpm.sh"
            elif command -v apt-get &> /dev/null; then
                pkg_manager="apt-get"
                speedtest_install_script="https://packagecloud.io/install/repositories/ookla/speedtest-cli/script.deb.sh"
            elif command -v apt &> /dev/null; then
                pkg_manager="apt"
                speedtest_install_script="https://packagecloud.io/install/repositories/ookla/speedtest-cli/script.deb.sh"
            fi

            if [[ -z $pkg_manager ]]; then
                echo "$(t "Error: Package manager not found. You may need to install Speedtest manually.")"
                return 1
            else
                echo "$(tf "Installing Speedtest using %s..." "$pkg_manager")"
                curl -s $speedtest_install_script | bash
                $pkg_manager install -y speedtest
            fi
        fi
    fi

    if ! command -v speedtest > /dev/null 2>&1; then
        echo "$(t "Speedtest is still unavailable after installation. Please install it manually.")"
        return 1
    fi
    echo "$(t "Note: Speedtest is a third-party tool; its interface and first-run license prompt are in English.")"
    speedtest
}

run_librespeed() {
    local nc='\033[0m'
    local ls_user="librespeed" # username
    local ls_bin="/usr/local/bin/librespeed-cli" # path to binary file
    local action launch=0

    if [ "$(id -u)" -ne 0 ]; then # block launch as root
        echo -e "$(t "${red}Run as root (needed for install and user management).${nc}")"
        return 1
    fi

    echo -e "$(t "${yellow}What do you want to do?\\n1) Use\\n2) Install/Update\\n3) Delete${nc}")" # Menu section
    read -rp ": " action 

    case "$action" in #Launch
        1)
            if [ -x "$ls_bin" ]; then
                launch=1
            else
                echo -e "$(t "${red}LibreSpeed is not installed!${nc}")"
                return 1
            fi
            ;;

        2)
            echo -e "$(t "${yellow}Installing/Updating LibreSpeed...${nc}")"
            (
                set -euo pipefail

                for dep in curl jq tar sha256sum install awk; do
                    command -v "$dep" &>/dev/null || { echo -e "$(tf "${red}Missing dependency: %s${nc}" "$dep")"; exit 1; }
                done

                # Architecture detection
                local arch
                case "$(uname -m)" in
                    x86_64|amd64)   arch=amd64 ;;
                    aarch64|arm64)  arch=arm64 ;;
                    armv7l|armv8l)  arch=armv7 ;;
                    armv6l)         arch=armv6 ;;
                    i386|i686)      arch=386 ;;
                    *) echo -e "$(tf "${red}Unsupported architecture: %s${nc}" "$(uname -m)")"; exit 1 ;;
                esac

                # tmp is not local: the EXIT trap of an older bash runs without the function's locals.
                local release_json version asset url sums_url expected actual
                local curl_opts=(--proto '=https' --tlsv1.2 -fsSL)
                tmp=$(mktemp -d) || exit 1
                trap 'rm -rf "$tmp"' EXIT

                release_json=$(curl "${curl_opts[@]}" "https://api.github.com/repos/librespeed/speedtest-cli/releases/latest") || exit 1 # official github api
                version=$(jq -r '.tag_name | ltrimstr("v")' <<<"$release_json") || exit 1
                if [[ -z "$version" || "$version" == "null" ]]; then
                    echo -e "$(t "${red}Invalid LibreSpeed release metadata${nc}")"
                    exit 1
                fi
                asset="librespeed-cli_${version}_linux_${arch}.tar.gz"

                url=$(jq -r --arg n "$asset" '.assets[] | select(.name==$n) | .browser_download_url' <<<"$release_json") || exit 1
                [ -n "$url" ] || { echo -e "$(tf "${red}No release asset named %s${nc}" "$asset")"; exit 1; }

                echo -e "$(tf "${yellow}Downloading %s...${nc}" "$asset")"
                curl "${curl_opts[@]}" -o "$tmp/$asset" "$url" || exit 1

                # checking hashsum, but it'll stil empty for else function 
                sums_url=$(jq -r '[.assets[] | select(.name | test("checksum|sha256";"i"))][0].browser_download_url // empty' <<<"$release_json") || exit 1
                if [ -n "$sums_url" ]; then
                    curl "${curl_opts[@]}" -o "$tmp/checksums" "$sums_url" || exit 1
                    expected=$(awk -v f="$asset" '$2==f || $2=="*" f {print $1}' "$tmp/checksums") || exit 1
                else
                    expected=$(jq -r --arg n "$asset" '.assets[] | select(.name==$n) | .digest // empty' <<<"$release_json") || exit 1
                    expected=${expected#sha256:}
                fi
                [ -n "$expected" ] || { echo -e "$(t "${red}No checksum available, aborting.${nc}")"; exit 1; }

                actual=$(sha256sum "$tmp/$asset" | awk '{print $1}') || exit 1
                if [ "$actual" != "$expected" ]; then
                    echo -e "$(tf "${red}Checksum mismatch!\\n expected: %s\\n actual:   %s${nc}" "$expected" "$actual")" #something is wrong with hashsum
                    exit 1
                fi
                echo -e "$(t "${green}Checksum OK.${nc}")" # all good with hashsum

                # Extract only the binary; install root-owned so the service user can't modify it
                tar -xzf "$tmp/$asset" -C "$tmp" librespeed-cli || exit 1
                command install -o root -g root -m 0755 "$tmp/librespeed-cli" "$ls_bin" || exit 1 # very low privilage permissions
                rm -f /usr/bin/librespeed-cli || exit 1
            ) || { echo -e "$(t "${red}Install failed.${nc}")"; return 1; } 
            launch=1
            ;;

        3)
            rm -f "$ls_bin" /usr/bin/librespeed-cli # Deleting librespeed-cli
            id -u "$ls_user" &>/dev/null && userdel "$ls_user"
            echo -e "$(t "${green}LibreSpeed was deleted!${nc}")" 
            ;;

        *)
            echo -e "$(t "${red}Invalid option.${nc}")"
            return 1
            ;;
    esac

    if [ "$launch" -eq 1 ]; then
        # Create the locked-down system account
        if ! id -u "$ls_user" &>/dev/null; then
            useradd --system --no-create-home --home-dir /nonexistent \
                    --shell "$(command -v nologin || echo /usr/sbin/nologin)" "$ls_user" \
                || { echo -e "$(tf "${red}Could not create user %s${nc}" "$ls_user")"; return 1; }
        fi
        echo -e "$(t "${green}Starting LibreSpeed...${nc}")"
        echo "$(t "Note: LibreSpeed is a third-party tool; its interface is in English.")"
        runuser -u "$ls_user" -- env -i HOME=/nonexistent PATH=/usr/bin:/bin "$ls_bin"
    fi
}

ip_validation() {
    ipv6_regex="^(([0-9a-fA-F]{1,4}:){7,7}[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,7}:|([0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,5}(:[0-9a-fA-F]{1,4}){1,2}|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1,3}|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,4}|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,5}|[0-9a-fA-F]{1,4}:((:[0-9a-fA-F]{1,4}){1,6})|:((:[0-9a-fA-F]{1,4}){1,7}|:)|fe80:(:[0-9a-fA-F]{0,4}){0,4}%[0-9a-zA-Z]{1,}|::(ffff(:0{1,4}){0,1}:){0,1}((25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9])\.){3,3}(25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9])|([0-9a-fA-F]{1,4}:){1,4}:((25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9])\.){3,3}(25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9]))$"
    ipv4_regex="^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9][0-9]?|0)\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9][0-9]?|0)$"
}

iplimit_main() {
    echo -e "$(t "\\n${green}\\t1.${plain} Install Fail2ban and configure IP Limit")"
    echo -e "$(t "${green}\\t2.${plain} Change Ban Duration")"
    echo -e "$(t "${green}\\t3.${plain} Unban Everyone")"
    echo -e "$(t "${green}\\t4.${plain} Ban Logs")"
    echo -e "$(t "${green}\\t5.${plain} Ban an IP Address")"
    echo -e "$(t "${green}\\t6.${plain} Unban an IP Address")"
    echo -e "$(t "${green}\\t7.${plain} Real-Time Logs")"
    echo -e "$(t "${green}\\t8.${plain} Service Status")"
    echo -e "$(t "${green}\\t9.${plain} Service Restart")"
    echo -e "$(t "${green}\\t10.${plain} Uninstall Fail2ban and IP Limit")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
    read -rp "$(t "Choose an option: ")" choice
    case "$choice" in
        0)
            show_menu
            ;;
        1)
            echo "$(t "IP Limit bans apply host-wide and can interrupt other clients behind a shared relay.")"
            confirm "$(t "Enable IP Limit and restart the running panel to apply the choice?")" "n"
            if [[ $? == 0 ]]; then
                install_iplimit
            else
                iplimit_main
            fi
            ;;
        2)
            local preference
            if ! preference=$(read_fail2ban_preference) || [[ "$preference" == "false" ]] || ! iplimit_jail_configured; then
                LOGE "$(t "Enable IP Limit before changing its ban duration.")"
                iplimit_main
                return
            fi
            read -rp "$(t "Please enter new Ban Duration in Minutes [default 30]: ")" NUM
            if [[ $NUM =~ ^[0-9]+$ ]] && ((10#$NUM > 525600)); then
                echo -e "$(t "${red}Ban duration is too large. Please enter minutes between 1 and 525600.${plain}")"
            elif [[ $NUM =~ ^[0-9]+$ ]]; then
                if command -v fail2ban-client > /dev/null 2>&1; then
                    create_iplimit_jails "$NUM" && fail2ban-client reload 3x-ipl
                else
                    echo -e "$(t "${yellow}Fail2ban is not installed, so this action is unavailable. Install it first with option 1.${plain}")"
                fi
            else
                echo -e "$(tf "${red}%s is not a number! Please, try again.${plain}" "${NUM}")"
            fi
            iplimit_main
            ;;
        3)
            confirm "$(t "Proceed with Unbanning everyone from IP Limit jail?")" "y"
            if [[ $? == 0 ]]; then
                if ! command -v fail2ban-client > /dev/null 2>&1; then
                    echo -e "$(t "${yellow}Fail2ban is not installed, so this action is unavailable. Install it first with option 1.${plain}")"
                elif fail2ban-client reload --restart --unban 3x-ipl; then
                    [[ -f "${iplimit_banned_log_path}" ]] && truncate -s 0 "${iplimit_banned_log_path}" 2> /dev/null
                    echo -e "$(t "${green}All users Unbanned successfully.${plain}")"
                fi
                iplimit_main
            else
                echo -e "$(t "${yellow}Cancelled.${plain}")"
            fi
            iplimit_main
            ;;
        4)
            show_banlog
            iplimit_main
            ;;
        5)
            read -rp "$(t "Enter the IP address you want to ban: ")" ban_ip
            ip_validation
            if [[ $ban_ip =~ $ipv4_regex || $ban_ip =~ $ipv6_regex ]]; then
                if ! command -v fail2ban-client > /dev/null 2>&1; then
                    echo -e "$(t "${yellow}Fail2ban is not installed, so this action is unavailable. Install it first with option 1.${plain}")"
                elif fail2ban-client set 3x-ipl banip "$ban_ip"; then
                    echo -e "$(tf "${green}IP Address %s has been banned successfully.${plain}" "${ban_ip}")"
                fi
            else
                echo -e "$(t "${red}Invalid IP address format! Please try again.${plain}")"
            fi
            iplimit_main
            ;;
        6)
            read -rp "$(t "Enter the IP address you want to unban: ")" unban_ip
            ip_validation
            if [[ $unban_ip =~ $ipv4_regex || $unban_ip =~ $ipv6_regex ]]; then
                if ! command -v fail2ban-client > /dev/null 2>&1; then
                    echo -e "$(t "${yellow}Fail2ban is not installed, so this action is unavailable. Install it first with option 1.${plain}")"
                elif fail2ban-client set 3x-ipl unbanip "$unban_ip"; then
                    echo -e "$(tf "${green}IP Address %s has been unbanned successfully.${plain}" "${unban_ip}")"
                fi
            else
                echo -e "$(t "${red}Invalid IP address format! Please try again.${plain}")"
            fi
            iplimit_main
            ;;
        7)
            if [[ -f /var/log/fail2ban.log ]]; then
                tail -f /var/log/fail2ban.log
            else
                echo -e "$(t "${yellow}Fail2ban log file not found. Install and start Fail2ban first with option 1.${plain}")"
            fi
            iplimit_main
            ;;
        8)
            if command -v fail2ban-client > /dev/null 2>&1; then
                if [[ $release == "alpine" ]]; then
                    rc-service fail2ban status
                else
                    service fail2ban status
                fi
            else
                echo -e "$(t "${yellow}Fail2ban is not installed, so there is no service status to show. Install it first with option 1.${plain}")"
            fi
            iplimit_main
            ;;
        9)
            if ! command -v fail2ban-client > /dev/null 2>&1; then
                echo -e "$(t "${yellow}Fail2ban is not installed, so it cannot be restarted. Install it first with option 1.${plain}")"
            elif [[ $release == "alpine" ]]; then
                rc-service fail2ban restart
            else
                systemctl restart fail2ban
            fi
            iplimit_main
            ;;
        10)
            remove_iplimit
            iplimit_main
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            iplimit_main
            ;;
    esac
}

read_fail2ban_preference() {
    (
        local envfile
        envfile=$(xui_env_file_path)
        if [[ -e "$envfile" ]]; then
            # shellcheck disable=SC1090
            source "$envfile" || return 1
        fi
        if [[ ${XUI_ENABLE_FAIL2BAN+x} ]]; then
            if [[ "$XUI_ENABLE_FAIL2BAN" == "true" ]]; then
                printf 'true\n'
            else
                printf 'false\n'
            fi
        fi
    )
}

persist_fail2ban_preference() {
    local choice="$1" envfile temp
    envfile=$(xui_env_file_path)
    if [[ -L "$envfile" ]]; then
        envfile=$(readlink -f -- "$envfile") || return 1
    fi
    mkdir -p -- "${envfile%/*}" || return 1
    temp=$(mktemp "${envfile}.XXXXXX") || return 1
    if [[ -e "$envfile" ]] && ! {
        cp -p -- "$envfile" "$temp" &&
            awk '!/^[[:space:]]*(export[[:space:]]+)?XUI_ENABLE_FAIL2BAN=/' "$envfile" > "$temp"
    }; then
        rm -f -- "$temp"
        return 1
    fi
    if ! printf 'XUI_ENABLE_FAIL2BAN=%s\n' "$choice" >> "$temp" || ! mv -f -- "$temp" "$envfile"; then
        rm -f -- "$temp"
        return 1
    fi
}

iplimit_jail_configured() {
    [[ -f /etc/fail2ban/jail.d/3x-ipl.conf ]] ||
        grep -Eq '^[[:space:]]*\[3x-ipl\]' /etc/fail2ban/jail.conf /etc/fail2ban/jail.local 2>/dev/null ||
        fail2ban-client status 3x-ipl > /dev/null 2>&1
}

setup_fail2ban_for_lifecycle() {
    local mode="$1" choice
    choice=$(read_fail2ban_preference) || return 1
    if [[ -z "$choice" ]] && iplimit_jail_configured; then
        # Preserve legacy jails, including later overrides to their enabled state.
        ensure_iplimit_ban_tools
        return
    fi
    if [[ -z "$choice" ]]; then
        choice=false
        if [[ "$mode" == "install" && "${NONINTERACTIVE:-1}" == "0" ]]; then
            echo "$(t "IP Limit bans apply host-wide and can interrupt other clients behind a shared relay.")"
            if confirm "$(t "Install Fail2ban and enable IP Limit?")" "n"; then
                choice=true
            fi
        fi
    fi
    persist_fail2ban_preference "$choice" || return 1
    if [[ "$choice" == "false" ]]; then
        echo "$(t "IP Limit enforcement is opted out.")"
        return 0
    fi
    if command -v fail2ban-client > /dev/null 2>&1 && iplimit_jail_configured; then
        ensure_iplimit_ban_tools || return 1
        fail2ban-client status 3x-ipl > /dev/null 2>&1 || start_iplimit_jail
        return
    fi
    XUI_ENABLE_FAIL2BAN=true setup_fail2ban_iplimit
}

setup_fail2ban_iplimit() {
    if ! command -v fail2ban-client &> /dev/null; then
        echo -e "$(t "${green}Fail2ban is not installed. Installing now...!${plain}\\n")"

        # Install fail2ban together with nftables. Recent fail2ban packages
        # default to `banaction = nftables-multiport` in /etc/fail2ban/jail.conf,
        # but the `nftables` package isn't pulled in as a dependency on most
        # minimal server images (Debian 12+, Ubuntu 24+, fresh RHEL-family).
        # Without `nft` in PATH the default sshd jail fails to ban with
        #   stderr: '/bin/sh: 1: nft: not found'
        # even though our own 3x-ipl jail uses iptables. Bundling the binary
        # at install time prevents that confusing log spam for new installs.
        case "${release}" in
            ubuntu)
                apt-get update
                if [[ "${os_version:-0}" -ge 2400 ]]; then
                    apt-get install python3-pip -y
                    python3 -m pip install pyasynchat --break-system-packages
                fi
                if [[ "${os_version:-0}" -ge 2200 ]]; then
                    apt-get install -y python3-systemd
                fi
                apt-get install fail2ban nftables -y
                ;;
            debian)
                apt-get update
                if [ "${os_version:-0}" -ge 12 ]; then
                    apt-get install -y python3-systemd
                fi
                apt-get install -y fail2ban nftables
                ;;
            armbian)
                apt-get update && apt-get install fail2ban nftables -y
                ;;
            fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol)
                if [[ "${release}" != "fedora" ]] && ! dnf repolist enabled 2> /dev/null | grep -qiw epel; then
                    dnf install -y epel-release \
                        || dnf install -y "https://dl.fedoraproject.org/pub/epel/epel-release-latest-$(rpm -E %rhel).noarch.rpm" \
                        || echo -e "$(t "${yellow}Could not enable the EPEL repository; fail2ban is only available from EPEL on this distro.${plain}")"
                fi
                dnf makecache -y && dnf -y install fail2ban nftables
                ;;
            centos)
                if [[ "${VERSION_ID}" =~ ^7 ]]; then
                    yum makecache -y && yum install epel-release -y
                    # On EL7 fail2ban pulls in firewalld, which is enabled on the
                    # next boot and blocks every panel/inbound port. The IP Limit
                    # jail uses raw iptables, so a firewalld that was not there
                    # before is not needed: keep it from starting on reboot.
                    rpm -q firewalld &> /dev/null && had_firewalld=1 || had_firewalld=0
                    yum -y install fail2ban nftables
                    if [[ "${had_firewalld}" == "0" ]] && rpm -q firewalld &> /dev/null; then
                        systemctl disable firewalld 2> /dev/null
                        echo -e "$(t "${yellow}firewalld was pulled in by fail2ban and has been disabled so it does not block your ports after a reboot.${plain}")
"
                    fi
                else
                    dnf makecache -y && dnf -y install fail2ban nftables
                fi
                ;;
            arch | manjaro | parch)
                pacman -Sy --noconfirm fail2ban nftables
                ;;
            alpine)
                apk add fail2ban nftables
                ;;
            *)
                echo -e "$(t "${red}Unsupported operating system. Please check the script and install the necessary packages manually.${plain}\\n")"
                return 1
                ;;
        esac

        if ! command -v fail2ban-client &> /dev/null; then
            echo -e "$(t "${red}Fail2ban installation failed.${plain}\\n")"
            return 1
        fi

        echo -e "$(t "${green}Fail2ban installed successfully!${plain}\\n")"
    else
        echo -e "$(t "${yellow}Fail2ban is already installed.${plain}\\n")"
    fi

    echo -e "$(t "${green}Configuring IP Limit...${plain}\\n")"

    # make sure there's no conflict for jail files
    iplimit_remove_conflicts || return 1

    # Check if log file exists
    if ! test -f "${iplimit_banned_log_path}"; then
        touch "$iplimit_banned_log_path" || return 1
    fi

    # Check if service log file exists so fail2ban won't return error
    if ! test -f "${iplimit_log_path}"; then
        touch "$iplimit_log_path" || return 1
    fi

    # Create the iplimit jail files
    # we didn't pass the bantime here to use the default value
    create_iplimit_jails || return 1

    start_iplimit_jail || return 1

    echo -e "$(t "${green}IP Limit installed and configured successfully!${plain}\\n")"
    return 0
}

configure_default_sshd_backend() {
    local config_dir="$1" auth_log="$2" jail_file
    local override="$config_dir/jail.d/3x-ipl-backend.conf"
    [[ ( "$release" == "debian" && ${os_version:-0} -ge 12 ) || ( "$release" == "ubuntu" && ${os_version:-0} -ge 2200 ) ]] || return 0
    [[ ! -e "$auth_log" && ! -e "$override" && ! -L "$override" && ! -e "$config_dir/paths-overrides.local" ]] || return 0

    # Repair the distro's stock SSH jail for journal-only hosts.
    awk '
        /^[[:space:]]*\[/ { section = $0 }
        section ~ /\[DEFAULT\]/ && /^[[:space:]]*backend[[:space:]]*=[[:space:]]*auto[[:space:]]*$/ { stock_backend = 1 }
        section ~ /\[sshd\]/ && /^[[:space:]]*backend[[:space:]]*=[[:space:]]*%[(]sshd_backend[)]s[[:space:]]*$/ { stock_ssh = 1 }
        section ~ /\[sshd\]/ && /^[[:space:]]*logpath[[:space:]]*=[[:space:]]*%[(]sshd_log[)]s[[:space:]]*$/ { stock_log = 1 }
        END { exit !(stock_backend && stock_ssh && stock_log) }
    ' "$config_dir/jail.conf" 2>/dev/null || return 0

    for jail_file in "$config_dir/jail.local" "$config_dir/jail.d/"*.conf "$config_dir/jail.d/"*.local; do
        [[ -f "$jail_file" ]] || continue
        if awk '
            /^[[:space:]]*\[/ { section = $0 }
            section ~ /\[(DEFAULT|sshd)\]/ && /^[[:space:]]*(backend|logpath)[[:space:]]*=/ { custom = 1 }
            END { exit !custom }
        ' "$jail_file"; then
            return 0
        fi
    done

    if ! /usr/bin/python3 -c 'from systemd import journal' > /dev/null 2>&1; then
        apt-get install -y python3-systemd || return 1
    fi
    printf '[sshd]\nbackend = systemd\n' > "$override"
}

start_iplimit_jail() {
    if fail2ban-client ping > /dev/null 2>&1; then
        fail2ban-client reload --if-exists 3x-ipl || return 1
    else
        configure_default_sshd_backend /etc/fail2ban /var/log/auth.log || return 1
        if [[ $release == "alpine" ]]; then
            rc-service fail2ban start && rc-update add fail2ban || return 1
        else
            systemctl start fail2ban && systemctl enable fail2ban || return 1
        fi
    fi
    fail2ban-client status 3x-ipl > /dev/null 2>&1
}

apply_iplimit_preference() {
    local choice="$1"
    persist_fail2ban_preference "$choice" || {
        LOGE "$(t "Could not save the IP Limit preference.")"
        return 1
    }
    export XUI_ENABLE_FAIL2BAN="$choice"
}

install_iplimit() {
    if apply_iplimit_preference true && setup_fail2ban_iplimit; then
        if check_status; then restart 0; fi
    else
        LOGE "$(t "IP Limit setup did not finish.")"
    fi
    before_show_menu
}

iplimit_can_uninstall() {
    local status dump jails
    status=$(LC_ALL=C fail2ban-client status 2>/dev/null) || return 1
    jails=$(sed -nE 's/^.*Jail list:[[:space:]]*//p' <<< "$status")
    [[ "$jails" == "3x-ipl" ]] || return 1
    dump=$(LC_ALL=C fail2ban-client -d 2>/dev/null) || return 1
    jails=$(grep -E "^\[['\"]add['\"]," <<< "$dump")
    # Require a known dump containing only the managed jail before removing the package.
    [[ "$jails" == "['add', '3x-ipl', "* && "$jails" != *$'\n'* ]]
}

remove_iplimit_jail() {
    if fail2ban-client status 3x-ipl > /dev/null 2>&1; then
        fail2ban-client stop 3x-ipl || return 1
    fi
    iplimit_remove_conflicts || return 1
    rm -f -- /etc/fail2ban/filter.d/3x-ipl.conf /etc/fail2ban/action.d/3x-ipl.conf /etc/fail2ban/jail.d/3x-ipl.conf
}

remove_iplimit() {
    echo -e "$(t "${green}\\t1.${plain} Only remove IP Limit configurations")"
    echo -e "$(t "${green}\\t2.${plain} Uninstall Fail2ban and IP Limit")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
    local num uninstall_package=false
    read -rp "$(t "Choose an option (a running panel will restart to apply the change): ")" num
    case "$num" in
        1 | 2)
            if [[ "$num" == "2" ]] && iplimit_can_uninstall; then
                uninstall_package=true
            fi
            if ! apply_iplimit_preference false || ! remove_iplimit_jail; then
                LOGE "$(t "IP Limit removal did not finish.")"
                return 1
            fi
            if [[ "$uninstall_package" == "true" ]]; then
                case "${release}" in
                    ubuntu | debian | armbian) apt-get remove -y fail2ban ;;
                    fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol) dnf remove -y fail2ban ;;
                    centos)
                        if [[ "${VERSION_ID}" =~ ^7 ]]; then yum remove -y fail2ban; else dnf remove -y fail2ban; fi
                        ;;
                    arch | manjaro | parch) pacman -R --noconfirm fail2ban ;;
                    alpine) apk del fail2ban ;;
                    *) false ;;
                esac || LOGE "$(t "Could not uninstall Fail2ban.")"
            elif [[ "$num" == "2" ]]; then
                echo "$(t "Keeping Fail2ban because other jails are present or its configuration could not be verified.")"
            fi
            if check_status; then restart 0; fi
            echo -e "$(t "${green}IP Limit removed. Future updates will respect this choice.${plain}\\n")"
            before_show_menu
            ;;
        0)
            show_menu
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            remove_iplimit
            ;;
    esac
}

show_banlog() {
    local system_log="/var/log/fail2ban.log"

    echo -e "$(t "${green}Checking ban logs...${plain}\\n")"

    if [[ $release == "alpine" ]]; then
        if [[ $(rc-service fail2ban status 2> /dev/null | grep -F 'status: started' -c) == 0 ]]; then
            echo -e "$(t "${red}Fail2ban service is not running!${plain}\\n")"
            return 1
        fi
    else
        if ! systemctl is-active --quiet fail2ban 2> /dev/null; then
            echo -e "$(t "${red}Fail2ban service is not running!${plain}\\n")"
            return 1
        fi
    fi

    if [[ -f "$system_log" ]]; then
        echo -e "$(t "${green}Recent system ban activities from fail2ban.log:${plain}")"
        grep "3x-ipl" "$system_log" | grep -E "Ban|Unban" | tail -n 10 || echo -e "$(t "${yellow}No recent system ban activities found${plain}")"
        echo ""
    fi

    if [[ -f "${iplimit_banned_log_path}" ]]; then
        echo -e "$(t "${green}3X-IPL ban log entries:${plain}")"
        if [[ -s "${iplimit_banned_log_path}" ]]; then
            grep -v "INIT" "${iplimit_banned_log_path}" | tail -n 10 || echo -e "$(t "${yellow}No ban entries found${plain}")"
        else
            echo -e "$(t "${yellow}Ban log file is empty${plain}")"
        fi
    else
        echo -e "$(tf "${red}Ban log file not found at: %s${plain}" "${iplimit_banned_log_path}")"
    fi

    echo -e "$(t "\\n${green}Current jail status:${plain}")"
    if command -v fail2ban-client > /dev/null 2>&1; then
        fail2ban-client status 3x-ipl 2> /dev/null || echo -e "$(t "${yellow}Unable to get jail status${plain}")"
    else
        echo -e "$(t "${yellow}Unable to get jail status${plain}")"
    fi
}

iplimit_ban_tools_present() {
    command -v iptables > /dev/null 2>&1 && command -v ip6tables > /dev/null 2>&1
}

# The 3x-ipl action bans with iptables and ip6tables, which Debian and Ubuntu do not
# install with fail2ban; without them a ban is listed by fail2ban and never applied.
ensure_iplimit_ban_tools() {
    iplimit_ban_tools_present && return 0
    case "${release}" in
        ubuntu | debian | armbian) apt-get update && apt-get install -y iptables ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol) dnf -y install iptables ;;
        centos)
            if [[ "${VERSION_ID}" =~ ^7 ]]; then yum -y install iptables; else dnf -y install iptables; fi
            ;;
        arch | manjaro | parch) pacman -Sy --noconfirm iptables ;;
        alpine) apk add iptables ;;
    esac
    if ! iplimit_ban_tools_present; then
        LOGE "$(t "IP Limit bans need iptables and ip6tables, which could not be installed.")"
        return 1
    fi
    # Bans recorded while the tools were missing get their rules when the jail restarts.
    if fail2ban-client status 3x-ipl > /dev/null 2>&1; then
        fail2ban-client restart 3x-ipl > /dev/null 2>&1 || return 1
    fi
}

create_iplimit_jails() {
    # Use default bantime if not passed => 30 minutes
    local bantime="${1:-30}"

    ensure_iplimit_ban_tools || return 1

    cat << EOF > /etc/fail2ban/jail.d/3x-ipl.conf || return 1
[3x-ipl]
enabled=true
backend=auto
filter=3x-ipl
action=3x-ipl
logpath=${iplimit_log_path}
maxretry=1
findtime=32
bantime=${bantime}m
EOF

    cat << EOF > /etc/fail2ban/filter.d/3x-ipl.conf || return 1
[Definition]
datepattern = ^%%Y/%%m/%%d %%H:%%M:%%S
failregex   = \[LIMIT_IP\]\s*Email\s*=\s*<F-USER>.+</F-USER>\s*\|\|\s*Disconnecting OLD IP\s*=\s*<ADDR>\s*\|\|\s*Timestamp\s*=\s*\d+
ignoreregex =
EOF

    # Ports to exempt from the ban so an over-limit proxy client can never lock
    # the administrator out of SSH or the panel. The ban still covers every other
    # TCP and UDP port (including all Xray inbounds, e.g. UDP-based Hysteria2), so
    # IP-limit keeps working for inbounds added later without regenerating these files.
    local ssh_ports
    ssh_ports=$(grep -oP '^[[:space:]]*Port[[:space:]]+\K[0-9]+' /etc/ssh/sshd_config 2>/dev/null | paste -sd, -)
    [[ -z "${ssh_ports}" ]] && ssh_ports="22"
    local panel_port
    panel_port=$(${xui_folder}/x-ui setting -show 2>/dev/null | grep -Eo 'port: .+' | awk '{print $2}')
    local exempt_ports="${ssh_ports}"
    [[ -n "${panel_port}" ]] && exempt_ports="${exempt_ports},${panel_port}"

    cat << EOF > /etc/fail2ban/action.d/3x-ipl.conf || return 1
[INCLUDES]
before = iptables-allports.conf

[Definition]
actionstart = <iptables> -N f2b-<name>
              <iptables> -A f2b-<name> -j <returntype>
              <iptables> -I <chain> -j f2b-<name>

actionstop = <iptables> -D <chain> -j f2b-<name>
             <actionflush>
             <iptables> -X f2b-<name>

actioncheck = <iptables> -n -L <chain> | grep -q 'f2b-<name>[ \t]'

actionban = <iptables> -I f2b-<name> 1 -s <ip> -p tcp -m multiport ! --dports <exemptports> -j <blocktype>
            <iptables> -I f2b-<name> 1 -s <ip> -p udp -m multiport ! --dports <exemptports> -j <blocktype>
            echo "\$(date +"%%Y/%%m/%%d %%H:%%M:%%S")   BAN   [Email] = <F-USER> [IP] = <ip> banned for <bantime> seconds." >> ${iplimit_banned_log_path}

actionunban = <iptables> -D f2b-<name> -s <ip> -p tcp -m multiport ! --dports <exemptports> -j <blocktype>
              <iptables> -D f2b-<name> -s <ip> -p udp -m multiport ! --dports <exemptports> -j <blocktype>
              echo "\$(date +"%%Y/%%m/%%d %%H:%%M:%%S")   UNBAN   [Email] = <F-USER> [IP] = <ip> unbanned." >> ${iplimit_banned_log_path}

[Init]
name = default
chain = INPUT
exemptports = ${exempt_ports}
EOF

    echo -e "$(tf "${green}Ip Limit jail files created with a bantime of %s minutes.${plain}" "${bantime}")"
}

iplimit_remove_conflicts() {
    local jail_files=(
        /etc/fail2ban/jail.conf
        /etc/fail2ban/jail.local
    )

    local file temp
    for file in "${jail_files[@]}"; do
        [[ -f "$file" ]] && grep -Eq '^[[:space:]]*\[3x-ipl\]' "$file" || continue
        if [[ -L "$file" ]]; then
            file=$(readlink -f -- "$file") || return 1
        fi
        temp=$(mktemp "${file}.XXXXXX") || return 1
        if ! {
            cp -p -- "$file" "$temp" &&
                awk '/^[[:space:]]*\[/ { managed = ($0 ~ /^[[:space:]]*\[3x-ipl\]/) } !managed' "$file" > "$temp" &&
                mv -f -- "$temp" "$file"
        }; then
            rm -f -- "$temp"
            return 1
        fi
    done
}

SSH_port_forwarding() {
    if [[ ! -x "${xui_folder}/x-ui" ]]; then
        LOGE "$(t "x-ui panel binary not found. Install the panel first.")"
        return 1
    fi
    local URL_lists=(
        "https://api4.ipify.org"
        "https://ipv4.icanhazip.com"
        "https://v4.api.ipinfo.io/ip"
        "https://ipv4.myexternalip.com/raw"
        "https://4.ident.me"
        "https://check-host.net/ip"
    )
    local server_ip=""
    for ip_address in "${URL_lists[@]}"; do
        local response=$(curl -s -w "\n%{http_code}" --max-time 3 "${ip_address}" 2> /dev/null)
        local http_code=$(echo "$response" | tail -n1)
        local ip_result=$(echo "$response" | sed '$d' | tr -d '[:space:]"')
        if [[ "${http_code}" == "200" && "${ip_result}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
            server_ip="${ip_result}"
            break
        fi
    done

    if [[ -z "$server_ip" ]]; then
        echo -e "$(t "${yellow}Could not auto-detect server IP from any provider.${plain}")"
        prompt_server_ipv4 || return 1
    fi

    local existing_webBasePath=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'webBasePath: .+' | awk '{print $2}')
    local existing_port=$(${xui_folder}/x-ui setting -show 2> /dev/null | grep -Eo 'port: .+' | awk '{print $2}')
    local existing_listenIP=$(${xui_folder}/x-ui setting -getListen 2> /dev/null | grep -Eo 'listenIP: .+' | awk '{print $2}')
    local existing_cert=$(${xui_folder}/x-ui setting -getCert 2> /dev/null | grep -Eo 'cert: .+' | awk '{print $2}')
    local existing_key=$(${xui_folder}/x-ui setting -getCert 2> /dev/null | grep -Eo 'key: .+' | awk '{print $2}')

    local config_listenIP=""
    local listen_choice=""

    if [[ -n "$existing_cert" && -n "$existing_key" ]]; then
        echo -e "$(t "${green}Panel is secure with SSL.${plain}")"
        before_show_menu
    fi
    if [[ -z "$existing_cert" && -z "$existing_key" && (-z "$existing_listenIP" || "$existing_listenIP" == "0.0.0.0") ]]; then
        echo -e "$(t "\\n${red}Warning: No Cert and Key found! The panel is not secure.${plain}")"
        echo "$(t "Please obtain a certificate or set up SSH port forwarding.")"
    fi

    if [[ -n "$existing_listenIP" && "$existing_listenIP" != "0.0.0.0" && (-z "$existing_cert" && -z "$existing_key") ]]; then
        echo -e "$(t "\\n${green}Current SSH Port Forwarding Configuration:${plain}")"
        echo -e "$(t "Standard SSH command:")"
        echo -e "${yellow}ssh -L 2222:${existing_listenIP}:${existing_port} root@${server_ip}${plain}"
        echo -e "$(t "\\nIf using SSH key:")"
        echo -e "${yellow}ssh -i <sshkeypath> -L 2222:${existing_listenIP}:${existing_port} root@${server_ip}${plain}"
        echo -e "$(t "\\nAfter connecting, access the panel at:")"
        echo -e "${yellow}http://localhost:2222${existing_webBasePath}${plain}"
    fi

    echo -e "$(t "\\nChoose an option:")"
    echo -e "$(t "${green}1.${plain} Set listen IP")"
    echo -e "$(t "${green}2.${plain} Clear listen IP")"
    echo -e "$(t "${green}0.${plain} Back to Main Menu")"
    read -rp "$(t "Choose an option: ")" num

    case "$num" in
        1)
            if [[ -z "$existing_listenIP" || "$existing_listenIP" == "0.0.0.0" ]]; then
                echo -e "$(t "\\nNo listenIP configured. Choose an option:")"
                echo -e "$(t "1. Use default IP (127.0.0.1)")"
                echo -e "$(t "2. Set a custom IP")"
                read -rp "$(t "Select an option (1 or 2): ")" listen_choice

                config_listenIP="127.0.0.1"
                [[ "$listen_choice" == "2" ]] && read -rp "$(t "Enter custom IP to listen on: ")" config_listenIP

                local set_output set_status=0
                set_output=$(${xui_folder}/x-ui setting -listenIP "${config_listenIP}" 2>&1) || set_status=$?
                # The CLI refuses an address this server does not have, or one an inbound holds.
                if [[ "$set_status" != 0 ]] || ! grep -Fxq "listen ${config_listenIP} set successfully" <<< "${set_output}"; then
                    printf '%s\n' "${set_output}" | translate_setting_output
                    LOGE "$(t "The listen IP was not set.")"
                    return 1
                fi
                echo -e "$(tf "${green}listen IP has been set to %s.${plain}" "${config_listenIP}")"
                echo -e "$(t "\\n${green}SSH Port Forwarding Configuration:${plain}")"
                echo -e "$(t "Standard SSH command:")"
                echo -e "${yellow}ssh -L 2222:${config_listenIP}:${existing_port} root@${server_ip}${plain}"
                echo -e "$(t "\\nIf using SSH key:")"
                echo -e "${yellow}ssh -i <sshkeypath> -L 2222:${config_listenIP}:${existing_port} root@${server_ip}${plain}"
                echo -e "$(t "\\nAfter connecting, access the panel at:")"
                echo -e "${yellow}http://localhost:2222${existing_webBasePath}${plain}"
                restart
            else
                config_listenIP="${existing_listenIP}"
                echo -e "$(tf "${green}Current listen IP is already set to %s.${plain}" "${config_listenIP}")"
            fi
            ;;
        2)
            local cleared clear_status=0
            cleared=$(${xui_folder}/x-ui setting -listenIP 0.0.0.0 2>&1) || clear_status=$?
            # Listening on every address is refused when an inbound holds the panel's port on one.
            if [[ "$clear_status" == 0 ]] && grep -Fxq "listen 0.0.0.0 set successfully" <<< "${cleared}"; then
                echo -e "$(t "${green}Listen IP has been cleared.${plain}")"
                restart
            else
                printf '%s\n' "${cleared}" | translate_setting_output
                LOGE "$(t "The listen IP was not cleared.")"
                return 1
            fi
            ;;
        0)
            show_menu
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            SSH_port_forwarding
            ;;
    esac
}

# PostgreSQL service management (for panels configured with XUI_DB_TYPE=postgres).

postgresql_installed() {
    command -v pg_lsclusters > /dev/null 2>&1 || command -v psql > /dev/null 2>&1 || command -v postgres > /dev/null 2>&1
}

# Prints "VER CLUSTER" of the first configured cluster on Debian-style installs (e.g. "16 main").
pg_cluster_info() {
    if command -v pg_lsclusters > /dev/null 2>&1; then
        pg_lsclusters 2> /dev/null | awk '$1 ~ /^[0-9]+$/ {print $1, $2; exit}'
    fi
}

# Resolves the systemd unit used to manage the PostgreSQL server.
pg_systemd_unit() {
    local info ver cluster
    info="$(pg_cluster_info)"
    if [[ -n "$info" ]]; then
        ver="${info%% *}"
        cluster="${info##* }"
        echo "postgresql@${ver}-${cluster}"
    elif [[ -f "/usr/lib/systemd/system/postgresql-${PG_TARGET_MAJOR}.service" ]]; then
        echo "postgresql-${PG_TARGET_MAJOR}"
    else
        echo "postgresql"
    fi
}

postgresql_status() {
    if ! postgresql_installed; then
        LOGE "$(t "PostgreSQL does not appear to be installed on this system.")"
        return 1
    fi
    if command -v pg_lsclusters > /dev/null 2>&1; then
        pg_lsclusters
    else
        systemctl status "$(pg_systemd_unit)" --no-pager
    fi
    echo ""
    if command -v ss > /dev/null 2>&1; then
        local listening
        listening=$(ss -ltnp 2> /dev/null | grep ':5432')
        if [[ -n "$listening" ]]; then
            echo -e "$(t "${green}PostgreSQL is listening on port 5432:${plain}")"
            echo "$listening"
        else
            echo -e "$(t "${red}Nothing is listening on port 5432 - the database is not running.${plain}")"
        fi
    fi
}

postgresql_start() {
    pg_require_installed || return 1
    if [[ $release == "alpine" ]]; then
        rc-service postgresql start
    else
        systemctl start "$(pg_systemd_unit)"
    fi
    sleep 1
    postgresql_status
}

postgresql_stop() {
    pg_require_installed || return 1
    if [[ $release == "alpine" ]]; then
        rc-service postgresql stop
    else
        systemctl stop "$(pg_systemd_unit)"
    fi
    LOGI "$(t "PostgreSQL stop signal sent.")"
}

postgresql_restart() {
    pg_require_installed || return 1
    if [[ $release == "alpine" ]]; then
        rc-service postgresql restart
    else
        systemctl restart "$(pg_systemd_unit)"
    fi
    sleep 1
    postgresql_status
}

postgresql_enable() {
    pg_require_installed || return 1
    if [[ $release == "alpine" ]]; then
        rc-update add postgresql default
    else
        systemctl enable "$(pg_systemd_unit)"
    fi
    if [[ $? == 0 ]]; then
        LOGI "$(t "PostgreSQL set to start automatically on boot.")"
    else
        LOGE "$(t "Failed to enable PostgreSQL autostart.")"
    fi
}

postgresql_log() {
    pg_require_installed || return 1
    local info ver cluster logfile
    info="$(pg_cluster_info)"
    if [[ -n "$info" ]]; then
        ver="${info%% *}"
        cluster="${info##* }"
        logfile="/var/log/postgresql/postgresql-${ver}-${cluster}.log"
    fi
    if [[ -n "$logfile" && -f "$logfile" ]]; then
        tail -n 40 "$logfile"
    elif command -v journalctl > /dev/null 2>&1; then
        journalctl -u "$(pg_systemd_unit)" -n 40 --no-pager
    else
        LOGE "$(t "No PostgreSQL log found.")"
    fi
}

pg_require_installed() {
    if ! postgresql_installed; then
        LOGE "$(t "PostgreSQL is not installed. Use option 1 (Install PostgreSQL) in this menu first.")"
        return 1
    fi
}

# Completely removes the PostgreSQL server and ALL of its databases from the system.
# Gated behind an explicit confirmation because this is system-wide and irreversible:
# any other application sharing this PostgreSQL instance loses its data too. Mirrors the
# package names used by pg_install_local() so the right packages are removed per distro.
purge_postgresql() {
    echo ""
    echo -e "$(t "${yellow}This panel was using PostgreSQL.${plain}")"
    echo -e "$(t "${red}WARNING:${plain} purging removes the PostgreSQL server and ${red}ALL${plain} of its databases on")"
    echo -e "$(t "this machine, including any used by other applications. This cannot be undone.")"
    confirm "$(t "Also purge PostgreSQL and delete all of its data?")" "n"
    if [[ $? != 0 ]]; then
        LOGI "$(t "Left PostgreSQL installed; its data was not removed.")"
        return 0
    fi

    if [[ $release == "alpine" ]]; then
        rc-service postgresql stop 2> /dev/null
        rc-update del postgresql 2> /dev/null
    else
        systemctl stop "$(pg_systemd_unit)" 2> /dev/null
        systemctl disable "$(pg_systemd_unit)" 2> /dev/null
    fi

    local pgdg_pkgs=()
    command -v rpm > /dev/null 2>&1 && mapfile -t pgdg_pkgs < <(rpm -qa --qf '%{NAME}\n' "postgresql${PG_TARGET_MAJOR}*")
    case "${release}" in
        ubuntu | debian | armbian)
            apt-get -y --purge remove 'postgresql*'
            apt-get -y autoremove --purge
            ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol)
            dnf remove -y postgresql postgresql-server postgresql-contrib "${pgdg_pkgs[@]}"
            ;;
        centos)
            if [[ "${VERSION_ID}" =~ ^7 ]]; then
                yum remove -y postgresql postgresql-server postgresql-contrib
            else
                dnf remove -y postgresql postgresql-server postgresql-contrib "${pgdg_pkgs[@]}"
            fi
            ;;
        arch | manjaro | parch)
            pacman -Rns --noconfirm postgresql
            ;;
        opensuse-tumbleweed | opensuse-leap)
            zypper -q remove -y postgresql postgresql-server postgresql-contrib
            ;;
        alpine)
            apk del postgresql postgresql-contrib postgresql-client
            ;;
        *)
            LOGE "$(tf "Unsupported distro for automatic PostgreSQL purge: %s. Remove it manually." "${release}")"
            return 1
            ;;
    esac

    rm -rf /var/lib/postgresql /var/lib/pgsql /var/lib/postgres /etc/postgresql
    LOGI "$(t "PostgreSQL has been purged.")"
}

# RHEL-family initdb writes pg_hba.conf host rules with ident auth, which
# compares the OS username against the Postgres role and always rejects the
# randomly generated panel role over TCP (#5806). Prepend password-auth rules
# scoped to the panel database; first match wins, and md5 also accepts
# scram-sha-256-stored verifiers, so this works on every supported distro.
# Mirrors pg_ensure_hba_password_auth() from install.sh.
pg_ensure_hba_password_auth() {
    local pg_db="$1"
    local hba_file
    hba_file=$(sudo -u postgres psql -tAc 'SHOW hba_file' 2> /dev/null | tr -d '[:space:]')
    [[ -n "${hba_file}" && -f "${hba_file}" ]] || return 0
    grep -Eq "^host[[:space:]]+${pg_db}[[:space:]]" "${hba_file}" && return 0
    local tmp
    tmp=$(mktemp) || return 1
    {
        echo "# Added by 3x-ui: allow password logins for the panel database."
        echo "host    ${pg_db}    all    127.0.0.1/32    md5"
        echo "host    ${pg_db}    all    ::1/128         md5"
        cat "${hba_file}"
    } > "${tmp}" || {
        rm -f "${tmp}"
        return 1
    }
    cat "${tmp}" > "${hba_file}" || {
        rm -f "${tmp}"
        return 1
    }
    rm -f "${tmp}"
    sudo -u postgres psql -tAc 'SELECT pg_reload_conf()' > /dev/null 2>&1 || true
}

# New installs get this PostgreSQL major from the official PGDG repository; distros or
# CPU architectures PGDG does not build for fall back to the distribution's own package.
PG_TARGET_MAJOR=18

pg_has_debian_cluster() {
    command -v pg_lsclusters > /dev/null 2>&1 && [[ -n "$(pg_lsclusters -h 2> /dev/null)" ]]
}

# Installs postgresql-${PG_TARGET_MAJOR} from apt.postgresql.org. On failure it removes the
# repository it added, so an unsupported release cannot break later `apt-get update` runs.
pg_apt_install_pgdg_server() {
    local list added_lists=()
    for list in /etc/apt/sources.list.d/pgdg.list /etc/apt/sources.list.d/pgdg.sources; do
        [[ -e "${list}" ]] || added_lists+=("${list}")
    done
    if apt-get install -y -q postgresql-common ca-certificates gnupg >&2 \
        && /usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y >&2 \
        && apt-get install -y -q "postgresql-${PG_TARGET_MAJOR}" >&2; then
        return 0
    fi
    for list in "${added_lists[@]}"; do
        rm -f "${list}"
    done
    apt-get update >&2 || true
    echo -e "$(tf "${yellow}PostgreSQL %s is not available for this system; installing the distribution's PostgreSQL instead.${plain}" "${PG_TARGET_MAJOR}")" >&2
    return 1
}

# Installs postgresql${PG_TARGET_MAJOR}-server from the PGDG yum repository (EL 8+ only); on
# failure it undoes the repository and module changes it made. The caller runs initdb.
pg_el_install_pgdg_server() {
    local elver
    elver=$(rpm -E %rhel 2> /dev/null)
    [[ "${elver}" =~ ^[0-9]+$ && "${elver}" -ge 8 ]] && command -v dnf > /dev/null 2>&1 || return 1
    [[ -f /var/lib/pgsql/data/PG_VERSION ]] && return 1
    local added_repo=false
    if ! rpm -q pgdg-redhat-repo > /dev/null 2>&1; then
        if dnf install -y -q "https://download.postgresql.org/pub/repos/yum/reporpms/EL-${elver}-$(uname -m)/pgdg-redhat-repo-latest.noarch.rpm" >&2; then
            added_repo=true
            dnf -qy module disable postgresql > /dev/null 2>&1 || true
        fi
    fi
    if rpm -q pgdg-redhat-repo > /dev/null 2>&1 \
        && dnf install -y -q "postgresql${PG_TARGET_MAJOR}-server" "postgresql${PG_TARGET_MAJOR}-contrib" >&2; then
        return 0
    fi
    if [[ "${added_repo}" == "true" ]]; then
        dnf -qy module reset postgresql > /dev/null 2>&1 || true
        dnf remove -y -q pgdg-redhat-repo >&2 || true
    fi
    echo -e "$(tf "${yellow}PostgreSQL %s is not available for this system; installing the distribution's PostgreSQL instead.${plain}" "${PG_TARGET_MAJOR}")" >&2
    return 1
}

# Installs a local PostgreSQL server and creates a dedicated xui user/database.
# Progress goes to stderr; on success the connection DSN is printed to stdout so
# callers can capture it. Mirrors install_postgres_local() from install.sh, so the
# panel can be set up without re-running the remote install script.
pg_install_local() {
    local pg_user pg_pass pg_db pg_host pg_port
    pg_pass=$(gen_random_string 24)
    pg_db="xui"
    pg_host="127.0.0.1"
    pg_port="5432"

    local pg_service="postgresql"
    case "${release}" in
        ubuntu | debian | armbian)
            apt-get update >&2 || return 1
            if pg_has_debian_cluster || ! pg_apt_install_pgdg_server; then
                apt-get install -y -q postgresql >&2 || return 1
            fi
            ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol | centos)
            if [[ "${release}" != "fedora" && "${release}" != "amzn" ]] && pg_el_install_pgdg_server; then
                pg_service="postgresql-${PG_TARGET_MAJOR}"
                [[ -f "/var/lib/pgsql/${PG_TARGET_MAJOR}/data/PG_VERSION" ]] \
                    || "/usr/pgsql-${PG_TARGET_MAJOR}/bin/postgresql-${PG_TARGET_MAJOR}-setup" initdb >&2 || return 1
            else
                if [[ "${release}" == "centos" && "${VERSION_ID}" =~ ^7 ]]; then
                    yum install -y postgresql-server postgresql-contrib >&2 || return 1
                else
                    dnf install -y -q postgresql-server postgresql-contrib >&2 || return 1
                fi
                [[ -d /var/lib/pgsql/data && -f /var/lib/pgsql/data/PG_VERSION ]] || postgresql-setup --initdb >&2 || return 1
            fi
            ;;
        arch | manjaro | parch)
            pacman -Sy --noconfirm postgresql >&2 || return 1
            if [[ ! -f /var/lib/postgres/data/PG_VERSION ]]; then
                sudo -u postgres initdb -D /var/lib/postgres/data >&2 || return 1
            fi
            ;;
        opensuse-tumbleweed | opensuse-leap)
            zypper -q install -y postgresql-server postgresql-contrib >&2 || return 1
            if [[ ! -f /var/lib/pgsql/data/PG_VERSION ]]; then
                command install -d -o postgres -g postgres -m 700 /var/lib/pgsql/data >&2 || return 1
                su - postgres -c "initdb -D /var/lib/pgsql/data" >&2 || return 1
            fi
            ;;
        alpine)
            apk add --no-cache postgresql postgresql-contrib >&2 || return 1
            if [[ ! -f /var/lib/postgresql/data/PG_VERSION ]]; then
                /etc/init.d/postgresql setup >&2 || return 1
            fi
            rc-update add postgresql default >&2 2> /dev/null || true
            rc-service postgresql start >&2 || return 1
            ;;
        *)
            echo -e "$(tf "${red}Unsupported distro for automatic PostgreSQL install: %s${plain}" "${release}")" >&2
            return 1
            ;;
    esac

    if [[ "${release}" != "alpine" ]]; then
        systemctl enable --now "${pg_service}" >&2 || return 1
    fi

    local i
    for i in 1 2 3 4 5; do
        sudo -u postgres psql -tAc 'SELECT 1' > /dev/null 2>&1 && break
        sleep 1
    done

    local existing_owner=""
    existing_owner=$(sudo -u postgres psql -tAc \
        "SELECT pg_catalog.pg_get_userbyid(datdba) FROM pg_database WHERE datname='${pg_db}'" 2> /dev/null \
        | tr -d '[:space:]')
    if [[ -n "${existing_owner}" && "${existing_owner}" != "postgres" ]]; then
        pg_user="${existing_owner}"
    else
        pg_user=$(gen_random_string 8)
    fi

    sudo -u postgres psql -tAc "SELECT 1 FROM pg_roles WHERE rolname='${pg_user}'" 2> /dev/null \
        | grep -q 1 \
        || sudo -u postgres psql -c "CREATE USER \"${pg_user}\" WITH PASSWORD '${pg_pass}';" >&2 || return 1

    sudo -u postgres psql -tAc "SELECT 1 FROM pg_database WHERE datname='${pg_db}'" 2> /dev/null \
        | grep -q 1 \
        || sudo -u postgres psql -c "CREATE DATABASE \"${pg_db}\" OWNER \"${pg_user}\";" >&2 || return 1

    sudo -u postgres psql -c "ALTER USER \"${pg_user}\" WITH PASSWORD '${pg_pass}';" >&2 || return 1

    pg_ensure_hba_password_auth "${pg_db}" \
        || echo -e "$(t "${yellow}Warning: could not update pg_hba.conf; PostgreSQL may reject the panel's TCP login (ident auth).${plain}")" >&2

    local pg_pass_enc
    pg_pass_enc=$(printf '%s' "${pg_pass}" | sed -e 's/%/%25/g' -e 's/:/%3A/g' -e 's/@/%40/g' -e 's|/|%2F|g' -e 's/?/%3F/g' -e 's/#/%23/g')

    echo "postgres://${pg_user}:${pg_pass_enc}@${pg_host}:${pg_port}/${pg_db}?sslmode=disable"
    return 0
}

# Installs the PostgreSQL client tools (pg_dump/pg_restore) used by in-panel backup.
pg_ensure_client() {
    if command -v pg_dump > /dev/null 2>&1 && command -v pg_restore > /dev/null 2>&1; then
        return 0
    fi
    echo -e "$(t "${yellow}Installing PostgreSQL client tools (pg_dump/pg_restore)...${plain}")" >&2
    case "${release}" in
        ubuntu | debian | armbian)
            apt-get update >&2 && apt-get install -y -q postgresql-client >&2 || return 1
            ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol)
            dnf install -y -q postgresql >&2 || return 1
            ;;
        centos)
            if [[ "${VERSION_ID}" =~ ^7 ]]; then
                yum install -y postgresql >&2 || return 1
            else
                dnf install -y -q postgresql >&2 || return 1
            fi
            ;;
        arch | manjaro | parch)
            pacman -Sy --noconfirm postgresql >&2 || return 1
            ;;
        opensuse-tumbleweed | opensuse-leap)
            zypper -q install -y postgresql >&2 || return 1
            ;;
        alpine)
            apk add --no-cache postgresql-client >&2 || return 1
            ;;
        *)
            return 1
            ;;
    esac
    command -v pg_dump > /dev/null 2>&1 && command -v pg_restore > /dev/null 2>&1
}

# Prints the major version of the installed pg_restore, or nothing when absent.
pg_client_major() {
    command -v pg_restore > /dev/null 2>&1 || return 1
    pg_restore --version 2> /dev/null | grep -oE '[0-9]+' | head -n 1
}

# Installs or upgrades the PostgreSQL client tools (pg_dump/pg_restore) so their
# major version is at least $1 (e.g. 17); with no argument any installed version
# is accepted. Falls back to the official PostgreSQL package repository when the
# distribution one is too old. Restoring a panel backup made by a newer pg_dump
# needs this:   x-ui pgclient <major>
pg_upgrade_client() {
    local want="$1" have
    if [[ -n "$want" && ! "$want" =~ ^[0-9]+$ ]]; then
        LOGE "$(tf "Invalid PostgreSQL major version '%s' (expected a number like 17)." "${want}")"
        return 1
    fi
    have=$(pg_client_major)
    if [[ -n "$have" ]]; then
        if [[ -z "$want" || "$have" -ge "$want" ]]; then
            LOGI "$(tf "PostgreSQL client tools are already installed (version %s)." "${have}")"
            return 0
        fi
        LOGI "$(tf "Installed PostgreSQL client tools are version %s; version %s or newer is required." "${have}" "${want}")"
    fi
    if [[ "${running_in_docker}" == "true" ]]; then
        LOGI "$(t "Note: packages installed inside the container are lost when the container is recreated.")"
    fi
    case "${release}" in
        ubuntu | debian | armbian)
            apt-get update >&2 || return 1
            if [[ -z "$want" ]]; then
                apt-get install -y -q postgresql-client >&2 || return 1
            elif ! apt-get install -y -q "postgresql-client-${want}" > /dev/null 2>&1; then
                LOGI "$(tf "postgresql-client-%s is not in the distribution repositories; adding the official PostgreSQL apt repository..." "${want}")"
                apt-get install -y -q postgresql-common ca-certificates gnupg >&2 || return 1
                /usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y >&2 || return 1
                apt-get install -y -q "postgresql-client-${want}" >&2 || return 1
            fi
            ;;
        fedora | amzn | virtuozzo | rhel | almalinux | rocky | ol | centos)
            local pkg_mgr="dnf"
            command -v dnf > /dev/null 2>&1 || pkg_mgr="yum"
            if [[ -z "$want" ]]; then
                "$pkg_mgr" install -y -q postgresql >&2 || return 1
            elif ! "$pkg_mgr" install -y -q "postgresql${want}" > /dev/null 2>&1; then
                local elver
                elver=$(rpm -E %rhel 2> /dev/null)
                if [[ ! "$elver" =~ ^[0-9]+$ ]]; then
                    LOGE "$(tf "Could not determine the Enterprise Linux release; install the PostgreSQL %s client tools manually." "${want}")"
                    return 1
                fi
                LOGI "$(tf "postgresql%s is not in the enabled repositories; adding the official PostgreSQL yum repository..." "${want}")"
                "$pkg_mgr" install -y "https://download.postgresql.org/pub/repos/yum/reporpms/EL-${elver}-$(uname -m)/pgdg-redhat-repo-latest.noarch.rpm" >&2 || return 1
                if [[ "$pkg_mgr" == "dnf" ]]; then
                    dnf -qy module disable postgresql >&2 || true
                fi
                "$pkg_mgr" install -y -q "postgresql${want}" >&2 || return 1
            fi
            ;;
        arch | manjaro | parch)
            pacman -Sy --noconfirm postgresql >&2 || return 1
            ;;
        opensuse-tumbleweed | opensuse-leap)
            if [[ -z "$want" ]] || ! zypper -q install -y "postgresql${want}" >&2; then
                zypper -q install -y postgresql >&2 || return 1
            fi
            ;;
        alpine)
            if [[ -z "$want" ]] || ! apk add --no-cache "postgresql${want}-client" >&2; then
                apk add --no-cache postgresql-client >&2 || return 1
            fi
            ;;
        *)
            LOGE "$(tf "Unsupported OS '%s'; install the PostgreSQL client tools manually." "${release}")"
            return 1
            ;;
    esac
    hash -r 2> /dev/null
    have=$(pg_client_major)
    if [[ -n "$want" && ( -z "$have" || "$have" -lt "$want" ) && -x "/usr/pgsql-${want}/bin/pg_restore" ]]; then
        ln -sf "/usr/pgsql-${want}/bin/pg_dump" /usr/local/bin/pg_dump 2> /dev/null || LOGE "$(t "Could not link the PostgreSQL client tools into /usr/local/bin.")"
        ln -sf "/usr/pgsql-${want}/bin/pg_restore" /usr/local/bin/pg_restore 2> /dev/null || LOGE "$(t "Could not link the PostgreSQL client tools into /usr/local/bin.")"
        hash -r 2> /dev/null
        have=$(pg_client_major)
    fi
    if [[ -z "$have" ]]; then
        LOGE "$(t "pg_dump/pg_restore are still unavailable after installation.")"
        return 1
    fi
    if [[ -n "$want" && "$have" -lt "$want" ]]; then
        LOGE "$(tf "PostgreSQL client tools are version %s after installation but %s or newer is required; install them manually." "${have}" "${want}")"
        return 1
    fi
    LOGI "$(tf "PostgreSQL client tools are ready (version %s)." "${have}")"
    return 0
}

# Writes XUI_DB_TYPE/XUI_DB_DSN into the service env file, preserving other entries.
pg_write_env() {
    local dsn="$1" envfile
    envfile="$(xui_env_file_path)"
    command install -d -m 755 "$(dirname "$envfile")"
    touch "$envfile"
    sed -i '/^XUI_DB_TYPE=/d; /^XUI_DB_DSN=/d' "$envfile"
    {
        echo "XUI_DB_TYPE=postgres"
        echo "XUI_DB_DSN=${dsn}"
    } >> "$envfile"
    chmod 600 "$envfile"
}

pg_install_server_action() {
    if postgresql_installed; then
        LOGI "$(t "PostgreSQL already appears to be installed on this system.")"
        confirm "$(t "Run setup anyway (ensures the xui database/user exist)?")" "n" || return 0
    fi
    LOGI "$(t "Installing PostgreSQL server and creating a dedicated user/database...")"
    local dsn
    dsn=$(pg_install_local)
    if [[ $? -ne 0 || -z "$dsn" ]]; then
        LOGE "$(t "PostgreSQL installation failed.")"
        return 1
    fi
    PG_LAST_DSN="$dsn"
    pg_ensure_client || LOGE "$(t "Could not install pg_dump/pg_restore (panel DB backup may be unavailable).")"
    echo ""
    LOGI "$(t "PostgreSQL is installed and ready.")"
    echo -e "$(tf "${green}Connection DSN:${plain} %s" "${dsn}")"
    echo -e "$(t "${yellow}Use option 2 to migrate your SQLite data and switch the panel to PostgreSQL.${plain}")"
}

# Copies the current SQLite data into PostgreSQL, then switches the panel over.
migrate_to_postgres() {
    if [[ ! -x "${xui_folder}/x-ui" ]]; then
        LOGE "$(t "x-ui is not installed.")"
        return 1
    fi
    echo ""
    echo -e "$(t "${yellow}This copies your current SQLite data into a PostgreSQL database,${plain}")"
    echo -e "$(t "${yellow}then switches the panel to PostgreSQL and restarts it.${plain}")"
    echo -e "$(t "${red}Any existing panel tables in the destination will be cleared and overwritten.${plain}")"
    confirm "$(t "Continue?")" "n" || return 0

    local dsn="" pg_mode
    if [[ -n "$PG_LAST_DSN" ]]; then
        echo -e "$(t "A PostgreSQL database was created in this session:")"
        echo -e "  ${green}${PG_LAST_DSN}${plain}"
        confirm "$(t "Migrate into this database?")" "y" && dsn="$PG_LAST_DSN"
    fi

    if [[ -z "$dsn" ]]; then
        echo ""
        echo -e "$(t "${green}\\t1.${plain} Install PostgreSQL locally and create a dedicated user/db (recommended)")"
        echo -e "$(t "${green}\\t2.${plain} Use an existing PostgreSQL server (enter DSN)")"
        read -rp "$(t "Choose [1]: ")" pg_mode
        pg_mode="${pg_mode:-1}"
        if [[ "$pg_mode" == "2" ]]; then
            while [[ -z "$dsn" ]]; do
                read -rp "$(t "Enter PostgreSQL DSN (postgres://user:pass@host:port/dbname?sslmode=disable): ")" dsn
                dsn="${dsn// /}"
            done
        else
            LOGI "$(t "Installing PostgreSQL locally (this may take a moment)...")"
            dsn=$(pg_install_local)
            if [[ $? -ne 0 || -z "$dsn" ]]; then
                LOGE "$(t "PostgreSQL installation failed. Aborting migration.")"
                return 1
            fi
            PG_LAST_DSN="$dsn"
        fi
    fi

    pg_ensure_client || LOGE "$(t "Could not install pg_dump/pg_restore (in-panel DB backup/restore may be unavailable).")"

    LOGI "$(t "Stopping panel to take a consistent snapshot...")"
    stop 0 > /dev/null 2>&1

    echo ""
    LOGI "$(t "Migrating data into PostgreSQL...")"
    local migrate_output migrate_status=0
    migrate_output=$(${xui_folder}/x-ui migrate-db --dsn "$dsn" 2>&1) || migrate_status=$?
    [[ -n "$migrate_output" ]] && printf '%s\n' "$migrate_output" | translate_setting_output
    if [[ $migrate_status -ne 0 ]]; then
        LOGE "$(t "Migration failed. The panel was NOT switched to PostgreSQL.")"
        start 0 > /dev/null 2>&1
        return 1
    fi

    pg_write_env "$dsn"
    LOGI "$(tf "Wrote database settings to %s (XUI_DB_TYPE=postgres)." "$(xui_env_file_path)")"
    LOGI "$(t "Restarting panel on PostgreSQL...")"
    restart 0
    sleep 1
    if check_status; then
        LOGI "$(t "Migration complete. The panel is now running on PostgreSQL.")"
    else
        LOGE "$(t "Panel did not come up. Check logs (main menu option 17). Your SQLite data is left intact.")"
    fi
}

pg_setup_auto_maintenance() {
    if [[ $EUID -ne 0 ]]; then
        LOGE "$(t "Run this option as root (sudo x-ui).")"
        return 1
    fi
    if [[ ! -x "${xui_folder}/x-ui" ]]; then
        LOGE "$(tf "x-ui is not installed at %s/x-ui." "${xui_folder}")"
        return 1
    fi
    local setup_script="${xui_folder}/scripts/install-postgres-maintenance.sh"
    if [[ ! -f "$setup_script" ]]; then
        local self_dir
        self_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
        if [[ -f "${self_dir}/scripts/install-postgres-maintenance.sh" ]]; then
            setup_script="${self_dir}/scripts/install-postgres-maintenance.sh"
        else
            LOGE "$(tf "Maintenance setup script not found at %s. Update x-ui first." "${setup_script}")"
            return 1
        fi
    fi

    echo ""
    echo -e "$(t "${green}=== PostgreSQL Automatic Maintenance Setup ===${plain}")"
    bash "$setup_script" --status || true
    echo ""
    echo -e "$(t "${yellow}This prepares local PostgreSQL 16-18 (Debian/Ubuntu with systemd) for optional${plain}")"
    echo -e "$(t "${yellow}automatic public.clients compaction:${plain}")"
    echo "$(t "  - Verifies the active local PostgreSQL target and restricted owner role")"
    echo "$(t "  - Installs matching pg_repack (>=1.5.3) and pgstattuple from configured apt sources if missing")"
    echo "$(t "  - Applies restricted owner-mode grants, data-directory helper, and minimal --x traversal ACLs")"
    echo "$(t "  - Enrolls the unprivileged xui-pg-maintenance runner, enables the 1-minute systemd timer,")"
    echo "$(t "    verifies runner readiness, and enables automatic maintenance (preserving schedule, default 03:00)")"
    echo -e "$(t "${yellow}No compaction is forced during setup; scheduled compaction runs only when thresholds are met.${plain}")"
    echo ""
    confirm "$(t "Continue with PostgreSQL automatic maintenance setup?")" "n" || return 0

    if bash "$setup_script" --provision --enable-timer --enable-setting; then
        echo ""
        LOGI "$(t "PostgreSQL automatic maintenance is configured and enabled.")"
        return 0
    fi
    echo ""
    LOGE "$(t "PostgreSQL automatic maintenance setup did not complete. Review the error above; no unsafe changes were forced.")"
    return 1
}

postgresql_menu() {
    echo -e "$(t "${green}\\t1.${plain} ${green}Install${plain} PostgreSQL (server + client + xui db)")"
    echo -e "$(t "${green}\\t2.${plain} Migrate SQLite ${green}->${plain} PostgreSQL")"
    echo -e "$(t "${green}\\t3.${plain} Status (clusters & port 5432)")"
    echo -e "$(t "${green}\\t4.${plain} ${green}Start${plain} PostgreSQL")"
    echo -e "$(t "${green}\\t5.${plain} ${red}Stop${plain} PostgreSQL")"
    echo -e "$(t "${green}\\t6.${plain} Restart PostgreSQL")"
    echo -e "$(t "${green}\\t7.${plain} ${green}Enable${plain} Autostart on boot")"
    echo -e "$(t "${green}\\t8.${plain} View PostgreSQL Log")"
    echo -e "$(t "${green}\\t9.${plain} Convert SQLite ${green}.db <-> .dump${plain}")"
    echo -e "$(t "${green}\\t10.${plain} Install/Upgrade client tools (pg_dump/pg_restore)")"
    echo -e "$(t "${green}\\t11.${plain} ${green}Setup & Enable${plain} Automatic Maintenance")"
    echo -e "$(t "${green}\\t0.${plain} Back to Main Menu")"
    read -rp "$(t "Choose an option: ")" choice
    case "$choice" in
        0)
            show_menu
            ;;
        1)
            pg_install_server_action
            postgresql_menu
            ;;
        2)
            migrate_to_postgres
            postgresql_menu
            ;;
        3)
            postgresql_status
            postgresql_menu
            ;;
        4)
            postgresql_start
            postgresql_menu
            ;;
        5)
            postgresql_stop
            postgresql_menu
            ;;
        6)
            postgresql_restart
            postgresql_menu
            ;;
        7)
            postgresql_enable
            postgresql_menu
            ;;
        8)
            postgresql_log
            postgresql_menu
            ;;
        9)
            migrate_db_prompt
            postgresql_menu
            ;;
        10)
            read -rp "$(t "Required PostgreSQL major version (empty = any): ")" pg_client_ver
            pg_upgrade_client "$pg_client_ver"
            postgresql_menu
            ;;
        11)
            pg_setup_auto_maintenance
            postgresql_menu
            ;;
        *)
            echo -e "$(t "${red}Invalid option. Please select a valid number.${plain}\\n")"
            postgresql_menu
            ;;
    esac
}

# Convert between the panel's SQLite database and a portable .dump (SQL text)
# file using the bundled x-ui binary. With no arguments it dumps the installed
# panel database; an optional second argument overrides the output path.
#   x-ui migrateDB [file.db|file.dump] [output]
migrate_db() {
    local input="$1" output="$2"
    local default_db="/etc/x-ui/x-ui.db"
    local bin="${xui_folder}/x-ui"

    [[ -z "$input" ]] && input="$default_db"

    if [[ ! -x "$bin" ]]; then
        LOGE "$(tf "x-ui binary not found at %s. Is the panel installed?" "${bin}")"
        return 1
    fi

    if ! "$bin" migrate-db -h 2>&1 | grep -q -- '-dump'; then
        LOGE "$(t "This x-ui build does not support .db <-> .dump conversion yet.")"
        LOGE "$(t "Update the panel first (x-ui update) to a version with 'migrate-db --dump/--restore'.")"
        return 1
    fi

    if [[ ! -f "$input" ]]; then
        LOGE "$(tf "Input file not found: %s" "${input}")"
        echo -e "$(t "Usage: ${green}x-ui migrateDB [file.db|file.dump] [output]${plain}")"
        return 1
    fi

    local mode
    case "$input" in
        *.db | *.sqlite | *.sqlite3)
            mode="dump"
            ;;
        *.dump | *.sql)
            mode="restore"
            ;;
        *)
            if head -c 16 "$input" | grep -q "SQLite format 3"; then
                mode="dump"
            else
                mode="restore"
            fi
            ;;
    esac

    if [[ "$mode" == "dump" ]]; then
        [[ -z "$output" ]] && output="${input%.*}.dump"
        if [[ -f "$output" ]]; then
            confirm "$(tf "Output %s already exists and will be overwritten. Continue?" "${output}")" "n" || return 0
        fi
        LOGI "$(t "Dumping SQLite database to SQL text:")"
        echo -e "  ${green}${input}${plain} -> ${green}${output}${plain}"
        local migrate_output migrate_status=0
        migrate_output=$("$bin" migrate-db --src "$input" --dump "$output" 2>&1) || migrate_status=$?
        [[ -n "$migrate_output" ]] && printf '%s\n' "$migrate_output" | translate_setting_output
        if [[ $migrate_status -eq 0 ]]; then
            LOGI "$(tf "Done. Wrote %s." "${output}")"
        else
            LOGE "$(t "Dump failed.")"
            return 1
        fi
    else
        [[ -z "$output" ]] && output="${input%.*}.db"
        if [[ "$output" == "$default_db" ]] && check_status > /dev/null 2>&1; then
            LOGE "$(tf "Refusing to restore into the live database (%s) while x-ui is running." "${default_db}")"
            LOGE "$(t "Stop the panel first (x-ui stop) or choose a different output path.")"
            return 1
        fi
        if [[ -f "$output" ]]; then
            confirm "$(tf "Output %s already exists and will be overwritten. Continue?" "${output}")" "n" || return 0
            rm -f "$output"
        fi
        LOGI "$(t "Rebuilding SQLite database from SQL text:")"
        echo -e "  ${green}${input}${plain} -> ${green}${output}${plain}"
        local migrate_output migrate_status=0
        migrate_output=$("$bin" migrate-db --restore "$input" --out "$output" 2>&1) || migrate_status=$?
        [[ -n "$migrate_output" ]] && printf '%s\n' "$migrate_output" | translate_setting_output
        if [[ $migrate_status -eq 0 ]]; then
            LOGI "$(tf "Done. Created %s." "${output}")"
        else
            LOGE "$(t "Restore failed.")"
            rm -f "$output"
            return 1
        fi
    fi
}

# Interactive wrapper around migrate_db for the menu: prompts for the paths and
# lets migrate_db auto-detect the direction.
migrate_db_prompt() {
    local default_db="/etc/x-ui/x-ui.db"
    local input output
    echo -e "$(t "Convert between a SQLite ${green}.db${plain} and a portable ${green}.dump${plain} (direction auto-detected).")"
    read -rp "$(tf "Input file [%s]: " "${default_db}")" input
    input="${input:-$default_db}"
    read -rp "$(t "Output file (leave empty to auto-name next to input): ")" output
    migrate_db "$input" "$output"
}

show_usage() {
    _uw() { local LC_ALL=C _s="$1" _w=0 _i=0 _b; while (( _i < ${#_s} )); do printf -v _b '%d' "'${_s:_i:1}"; if (( _b >= 240 )); then _w=$((_w+2)); _i=$((_i+4)); elif (( _b >= 224 )); then _w=$((_w+2)); _i=$((_i+3)); elif (( _b >= 192 )); then _w=$((_w+1)); _i=$((_i+2)); else _w=$((_w+1)); _i=$((_i+1)); fi; done; printf '%s' "$_w"; }
    _ui() { local _d; _d="$(t "$2")"; printf '%s  %b%s%b%-*s - %s%*s│\n' "$3" "${blue}" "$1" "${plain}" $((26 - $(_uw "$1"))) '' "${_d}" $((33 - $(_uw "${_d}"))) ''; }
    echo "┌────────────────────────────────────────────────────────────────┐"
    printf '│  %b%s%b%*s│\n' "${blue}" "$(t "x-ui control menu usages (subcommands):")" "${plain}" $((62 - $(_uw "$(t "x-ui control menu usages (subcommands):")"))) ''
    echo "│                                                                │"
    _ui "x-ui" "Admin Management Script" "│"
    _ui "x-ui start" "Start" "│"
    _ui "x-ui stop" "Stop" "│"
    _ui "x-ui restart" "Restart" "│"
    _ui "x-ui restart-xray" "Restart Xray" "|"
    _ui "x-ui status" "Current Status" "│"
    _ui "x-ui settings" "Current Settings" "│"
    _ui "x-ui enable" "Enable Autostart on OS Startup" "│"
    _ui "x-ui disable" "Disable Autostart on OS Startup" "│"
    _ui "x-ui log" "Check logs" "│"
    _ui "x-ui banlog" "Check Fail2ban ban logs" "│"
    _ui "x-ui update" "Update" "│"
    _ui "x-ui update-dev" "Update to Dev channel (latest)" "│"
    _ui "x-ui update-all-geofiles" "Update all geo files" "│"
    _ui "x-ui migrateDB [file]" "Convert .db <-> .dump (SQLite)" "│"
    _ui "x-ui pgclient [ver]" "Upgrade pg_dump/pg_restore tools" "│"
    _ui "x-ui legacy" "Legacy version" "│"
    _ui "x-ui install" "Install" "│"
    _ui "x-ui uninstall" "Uninstall" "│"
    echo "└────────────────────────────────────────────────────────────────┘"
}

show_menu() {
    _mw() { local LC_ALL=C _s="$1" _w=0 _i=0 _b; while (( _i < ${#_s} )); do printf -v _b '%d' "'${_s:_i:1}"; if (( _b >= 240 )); then _w=$((_w+2)); _i=$((_i+4)); elif (( _b >= 224 )); then _w=$((_w+2)); _i=$((_i+3)); elif (( _b >= 192 )); then _w=$((_w+1)); _i=$((_i+2)); else _w=$((_w+1)); _i=$((_i+1)); fi; done; printf '%s' "$_w"; }
    _mi() { local _l _c="│"; _l="$(t "$2")"; [[ "$1" == "15." ]] && _c="|"; printf '%s  %b%s%b %s%*s│\n' "${_c}" "${green}" "$1" "${plain}" "${_l}" $((44 - $(_mw "$1") - $(_mw "${_l}"))) ''; }
    echo -e "\n╔────────────────────────────────────────────────╗"
    printf '│  %b%s%b%*s│\n' "${green}" "$(t "3X-UI Panel Management Script")" "${plain}" $((45 - $(_mw "$(t "3X-UI Panel Management Script")"))) '' 
    _mi "0." "Exit Script"
    echo "│────────────────────────────────────────────────│"
    _mi "1." "Install"
    _mi "2." "Update"
    _mi "3." "Update to Dev Channel (latest commit)"
    _mi "4." "Update Menu"
    _mi "5." "Legacy Version"
    _mi "6." "Uninstall"
    echo "│────────────────────────────────────────────────│"
    _mi "7." "Reset Username & Password"
    _mi "8." "Reset Web Base Path"
    _mi "9." "Reset Settings"
    _mi "10." "Change Port"
    _mi "11." "View Current Settings"
    echo "│────────────────────────────────────────────────│"
    _mi "12." "Start"
    _mi "13." "Stop"
    _mi "14." "Restart"
    _mi "15." "Restart Xray"
    _mi "16." "Check Status"
    _mi "17." "Logs Management"
    echo "│────────────────────────────────────────────────│"
    _mi "18." "Enable Autostart"
    _mi "19." "Disable Autostart"
    echo "│────────────────────────────────────────────────│"
    _mi "20." "SSL Certificate Management"
    _mi "21." "Cloudflare SSL Certificate"
    _mi "22." "IP Limit Management"
    _mi "23." "Firewall Management"
    _mi "24." "SSH Port Forwarding Management"
    _mi "25." "PostgreSQL Management"
    echo "│────────────────────────────────────────────────│"
    _mi "26." "Enable BBR"
    _mi "27." "Update Geo Files"
    _mi "28." "Speedtest by Ookla"
    _mi "29." "Librespeed"
    _mi "30." "Language / 语言"
    echo "╚────────────────────────────────────────────────╝"
    show_status
    echo && read -rp "$(t "Please enter your selection [0-30]: ")" num

    case "${num}" in
        0)
            exit 0
            ;;
        1)
            check_uninstall && install_panel
            ;;
        2)
            check_install && update
            ;;
        3)
            check_install && update_dev
            ;;
        4)
            check_install && update_menu
            ;;
        5)
            check_install && legacy_version
            ;;
        6)
            check_install && uninstall
            ;;
        7)
            check_install && reset_user
            ;;
        8)
            check_install && reset_webbasepath
            ;;
        9)
            check_install && reset_config
            ;;
        10)
            check_install && set_port
            ;;
        11)
            check_install && check_config
            ;;
        12)
            check_install && start
            ;;
        13)
            check_install && stop
            ;;
        14)
            check_install && restart
            ;;
        15)
            check_install && restart_xray
            ;;
        16)
            check_install && status
            ;;
        17)
            check_install && show_log
            ;;
        18)
            check_install && enable
            ;;
        19)
            check_install && disable
            ;;
        20)
            ssl_cert_issue_main
            ;;
        21)
            ssl_cert_issue_CF
            ;;
        22)
            iplimit_main
            ;;
        23)
            firewall_menu
            ;;
        24)
            SSH_port_forwarding
            ;;
        25)
            postgresql_menu
            ;;
        26)
            bbr_menu
            ;;
        27)
            update_geo
            ;;
        28)
            run_speedtest
            ;;
        29)
            run_librespeed
            ;;
        30)
            select_language
            ;;
        *)
            LOGE "$(t "Please enter the correct number [0-30]")"
            ;;
    esac
}

if [[ $# -gt 0 ]]; then
    case $1 in
        "start")
            check_install 0 && start 0
            ;;
        "stop")
            check_install 0 && stop 0
            ;;
        "restart")
            check_install 0 && restart 0
            ;;
        "restart-xray")
            check_install 0 && restart_xray 0
            ;;
        "status")
            check_install 0 && status 0
            ;;
        "settings")
            check_install 0 && check_config 0
            ;;
        "enable")
            check_install 0 && enable 0
            ;;
        "disable")
            check_install 0 && disable 0
            ;;
        "log")
            check_install 0 && show_log 0
            ;;
        "banlog")
            check_install 0 && show_banlog 0
            ;;
        "setup-fail2ban")
            setup_fail2ban_for_lifecycle "${2:-update}"
            ;;
        "refresh-ip-ssl-job")
            ip_ssl_refresh_runner /root/cert/ip
            ;;
        "update")
            check_install 0 && update 0
            ;;
        "update-dev")
            check_install 0 && update_dev 0
            ;;
        "legacy")
            check_install 0 && legacy_version 0
            ;;
        "install")
            check_uninstall 0 && install_panel 0
            ;;
        "uninstall")
            check_install 0 && uninstall 0
            ;;
        "update-all-geofiles")
            geo_updated=0
            if check_install 0 && update_all_geofiles 0; then
                [[ $geo_updated -eq 0 ]] || restart 0
            fi
            ;;
        "migrateDB")
            migrate_db "$2" "$3"
            ;;
        "pgclient")
            pg_upgrade_client "$2"
            ;;
        *) show_usage ;;
    esac
else
    show_menu
fi
